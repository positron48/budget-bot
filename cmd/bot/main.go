// Command budget-bot runs the Telegram bot.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // Use embedded zones for payment reminders when system tzdata is unavailable.

	botpkg "budget-bot/internal/bot"
	"budget-bot/internal/bot/ui"
	"budget-bot/internal/llm"
	"budget-bot/internal/pkg/config"
	"budget-bot/internal/pkg/db"
	botlogger "budget-bot/internal/pkg/logger"

	grpcwire "budget-bot/internal/grpc"
	"budget-bot/internal/metrics"
	"budget-bot/internal/repository"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.uber.org/zap"
	"golang.org/x/net/proxy"
)

func main() {
	// Load config
	cfg, err := config.Load()
	if err != nil {
		panic(fmt.Errorf("config error: %w", err))
	}

	// Logger
	log, err := botlogger.New(cfg.Logging.Level)
	if err != nil {
		panic(fmt.Errorf("logger init error: %w", err))
	}
	defer log.Sync() //nolint:errcheck

	log.Info("starting bot")

	// Telegram bot init with optional BaseURL for emulator.
	// Important: we must build and pass HTTP client to constructor, because
	// the library does an initial `getMe()` call inside `NewBotAPIWithClient`.
	apiEndpoint := tgbotapi.APIEndpoint
	if cfg.Telegram.APIBaseURL != "" {
		apiEndpoint = normalizeAPIEndpoint(cfg.Telegram.APIBaseURL)
	}

	httpClient := &http.Client{Timeout: telegramClientTimeout(cfg.Telegram.UpdatesTimeout)}
	if cfg.Telegram.Socks5Proxy != "" {
		tr, err := buildTelegramSocks5Transport(cfg.Telegram.Socks5Proxy, log, cfg.Telegram.UpdatesTimeout)
		if err != nil {
			log.Fatal("failed to build socks5 transport", zap.Error(err))
		}
		httpClient.Transport = tr
	}

	bot, err := tgbotapi.NewBotAPIWithClient(cfg.Telegram.Token, apiEndpoint, telegramHTTPClient{client: httpClient, token: cfg.Telegram.Token})
	if err != nil {
		log.Fatal("failed to init bot", zap.Error(err))
	}
	bot.Debug = cfg.Telegram.Debug

	log.Info("authorized on account", zap.String("username", bot.Self.UserName))

	// Ensure data dir exists and DB is migrated
	if err := os.MkdirAll("./data", 0o755); err != nil {
		log.Fatal("failed to create data dir", zap.Error(err))
	}
	dbConn, err := db.OpenAndMigrate(cfg.Database.DSN, "./migrations", log)
	if err != nil {
		log.Fatal("database init failed", zap.Error(err))
	}

	// Graceful shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Handler wiring
	stateRepo := repository.NewSQLiteDialogStateRepository(dbConn)
	sessionRepo := repository.NewSQLiteSessionRepository(dbConn)
	mappingRepo := repository.NewSQLiteCategoryMappingRepository(dbConn)
	prefsRepo := repository.NewSQLitePreferencesRepository(dbConn)
	draftRepo := repository.NewSQLiteDraftRepository(dbConn)
	opCtxRepo := repository.NewSQLiteOperationContextRepository(dbConn)

	// Wire OAuth clients
	catClient, reportClient, tenantClient, txClient, oauthClient, authClient, accountClient, paymentClient := grpcwire.WireClients(log)

	// Create OAuth manager
	oauthManager := botpkg.NewOAuthManagerWithAuthClient(oauthClient, authClient, sessionRepo, log, cfg.OAuth.WebBaseURL)

	h := botpkg.NewHandler(bot, stateRepo, oauthManager, mappingRepo, catClient, log).
		WithPreferences(prefsRepo).
		WithDrafts(draftRepo).
		WithOperationContexts(opCtxRepo).
		WithCategoryClient(catClient).
		WithReportClient(reportClient).
		WithTransactionClient(txClient).
		WithAccountClient(accountClient).
		WithTenantClient(tenantClient)
	if cfg.OpenRouter.Enable {
		if cfg.OpenRouter.APIKey == "" || cfg.OpenRouter.Model == "" {
			log.Warn("openrouter enabled but API key/model is not configured; llm fallback disabled")
		} else {
			h.WithLLM(llm.NewOpenRouterClientWithSocks5Proxy(
				cfg.OpenRouter.BaseURL,
				cfg.OpenRouter.APIKey,
				cfg.OpenRouter.Model,
				cfg.OpenRouter.Timeout,
				cfg.OpenRouter.Socks5Proxy,
			), true)
		}
	}

	if cfg.OpenRouter.Enable && cfg.OpenRouter.APIKey != "" && cfg.OpenRouter.ReceiptModel != "" {
		receiptReader := llm.NewOpenRouterClientWithSocks5Proxy(cfg.OpenRouter.BaseURL, cfg.OpenRouter.APIKey, cfg.OpenRouter.ReceiptModel, max(cfg.OpenRouter.Timeout, 45*time.Second), cfg.OpenRouter.Socks5Proxy)
		h.WithPhotoReceipts(dbConn, receiptReader, apiEndpoint)
	}
	h.WithReceiptDB(dbConn)
	h.WithPayments(paymentClient, dbConn)
	go h.RunPaymentReminders(ctx)
	go func() {
		for _, locale := range []string{"", "ru", "en"} {
			if _, err := bot.Request(ui.PrivateCommands(locale)); err != nil {
				log.Warn("failed to register private chat commands", zap.String("locale", locale), zap.Error(err))
			}
		}
	}()

	http.HandleFunc("/internal/telegram/link", h.WebLink)
	http.Handle("/internal/telegram/feedback", botpkg.NewFeedbackHandler(bot, cfg.Telegram.FeedbackChatID))

	// Webhook mode vs long polling
	if cfg.Telegram.WebhookEnable {
		// Determine webhook URL
		var webhookURL string
		if cfg.Telegram.WebhookURL != "" {
			// Use explicit webhook URL if provided
			webhookURL = cfg.Telegram.WebhookURL
		} else if cfg.Telegram.WebhookDomain != "" {
			// Build webhook URL from domain and path
			webhookURL = strings.TrimSuffix(cfg.Telegram.WebhookDomain, "/") + cfg.Telegram.WebhookPath
		} else {
			log.Fatal("webhook enabled but neither webhook_url nor webhook_domain is configured")
		}

		log.Info("setting webhook", zap.String("url", webhookURL))

		// Set webhook using the configured API base URL
		whCfg, _ := tgbotapi.NewWebhook(webhookURL)
		if _, err := bot.Request(whCfg); err != nil {
			log.Fatal("failed to set webhook", zap.Error(err))
		}

		log.Info("webhook set successfully")

		// Serve webhook on configured path
		http.HandleFunc(cfg.Telegram.WebhookPath, func(w http.ResponseWriter, r *http.Request) {
			update, err := bot.HandleUpdate(r)
			if err != nil {
				log.Warn("webhook handle error", zap.Error(err))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if update != nil {
				go h.HandleUpdate(context.Background(), *update)
			}
			w.WriteHeader(http.StatusOK)
		})
		// Health and metrics on same server
		http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OK")) })
		if cfg.Metrics.Enabled {
			http.Handle("/metrics", metrics.Handler())
		}

		log.Info("starting HTTP server for webhook", zap.String("address", cfg.Server.Address))
		go func() { _ = http.ListenAndServe(cfg.Server.Address, nil) }()

		// Wait for shutdown signal
		<-ctx.Done()

		// Clean up webhook on shutdown using the configured API base URL
		log.Info("cleaning up webhook")
		if _, err := bot.Request(tgbotapi.DeleteWebhookConfig{}); err != nil {
			log.Warn("failed to delete webhook", zap.Error(err))
		} else {
			log.Info("webhook deleted successfully")
		}

		log.Info("shutting down")
		return
	}

	// Health endpoint and metrics (optional) for long polling
	go func() {
		http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OK")) })
		if cfg.Metrics.Enabled {
			http.Handle("/metrics", metrics.Handler())
		}
		_ = http.ListenAndServe(cfg.Server.Address, nil)
	}()

	// Long polling loop
	u := tgbotapi.NewUpdate(0)
	u.Timeout = cfg.Telegram.UpdatesTimeout
	updates := bot.GetUpdatesChan(u)
	for {
		select {
		case <-ctx.Done():
			log.Info("shutting down")
			return
		case update := <-updates:
			if update.Message != nil && len(update.Message.Photo) > 0 {
				go h.HandleUpdate(ctx, update)
				continue
			}
			h.HandleUpdate(ctx, update)
		}
	}

	// end of main
}

// normalizeAPIEndpoint ensures endpoint string is a valid format expected by tgbotapi: it must contain exactly two %s placeholders for token and method.
func normalizeAPIEndpoint(base string) string {
	s := strings.TrimSpace(base)
	// Fix encoded placeholders
	s = strings.ReplaceAll(s, "%25s", "%s")
	// If it already has exactly two placeholders, keep as-is
	if strings.Count(s, "%s") == 2 {
		return s
	}
	// If the placeholder count is wrong or missing, rebuild using parsed URL
	if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
		path := strings.TrimSuffix(u.Path, "/")
		return u.Scheme + "://" + u.Host + path + "/bot%s/%s"
	}
	// Fallback: just append the correct suffix
	if strings.HasSuffix(s, "/") {
		return s + "bot%s/%s"
	}
	return s + "/bot%s/%s"
}

// Telegram may hold a getUpdates request for the whole configured poll interval.
func telegramClientTimeout(updatesTimeout int) time.Duration {
	timeout := time.Duration(updatesTimeout)*time.Second + 30*time.Second
	if timeout < 30*time.Second {
		return 30 * time.Second
	}
	return timeout
}

type telegramHTTPClient struct {
	client *http.Client
	token  string
}

func (c telegramHTTPClient) Do(req *http.Request) (*http.Response, error) {
	response, err := c.client.Do(req)
	var urlErr *url.Error
	if c.token != "" && errors.As(err, &urlErr) {
		safe := *urlErr
		safe.URL = strings.ReplaceAll(safe.URL, c.token, "[redacted]")
		// Keep the underlying network error available to errors.Is/errors.As.
		err = &safe
	}
	return response, err
}

func buildTelegramSocks5Transport(raw string, log *zap.Logger, updatesTimeout int) (*http.Transport, error) {
	proxyAddr, auth, err := normalizeSocks5Proxy(raw)
	if err != nil {
		return nil, err
	}

	dialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("init socks5 dialer for Telegram: %w", err)
	}

	// Match the approach used in `english-ai-bot`:
	// explicitly configure timeouts and disable proxy env vars.
	transport := &http.Transport{
		Proxy: nil, // ensure we don't use HTTP_PROXY env vars for Telegram
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			return dialer.Dial(network, addr)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: telegramClientTimeout(updatesTimeout) - 10*time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          10,
	}

	log.Info("telegram socks5 proxy enabled", zap.String("addr", proxyAddr))
	return transport, nil
}

func normalizeSocks5Proxy(raw string) (hostPort string, auth *proxy.Auth, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil, fmt.Errorf("empty socks5 proxy")
	}
	// Accept "ip:port" shorthand.
	if !strings.Contains(s, "://") {
		s = "socks5://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", nil, fmt.Errorf("parse socks5 proxy: %w", err)
	}
	if u.Host == "" {
		return "", nil, fmt.Errorf("parse socks5 proxy: missing host:port in %q", raw)
	}
	var a *proxy.Auth
	if u.User != nil {
		pass, _ := u.User.Password()
		a = &proxy.Auth{User: u.User.Username(), Password: pass}
	}
	return u.Host, a, nil
}
