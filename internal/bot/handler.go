// Package bot contains the core Telegram bot business logic.
package bot

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

	"budget-bot/internal/bot/ui"
	"budget-bot/internal/domain"
	grpcclient "budget-bot/internal/grpc"
	"budget-bot/internal/llm"
	"budget-bot/internal/metrics"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler wires bot dependencies and handles Telegram updates.
type Handler struct {
	bot        *tgbotapi.BotAPI
	states     repository.DialogStateRepository
	auth       *OAuthManager
	logger     *zap.Logger
	parser     *MessageParser
	categories grpcclient.CategoryClient
	mappings   repository.CategoryMappingRepository
	matcher    *CategoryMatcher
	nameMapper *CategoryNameMapper
	txClient   grpcclient.TransactionClient
	receiptDB  *sql.DB
	photos     *photoReceipts
	payments   *paymentHandler
	accounts   grpcclient.AccountClient
	prefs      repository.PreferencesRepository
	report     grpcclient.ReportClient
	drafts     repository.DraftRepository
	opCtxs     repository.OperationContextRepository
	tenants    grpcclient.TenantClient
	fmt        *ui.MessageFormatter
	llm        llm.CategorySuggester
	llmEnabled bool
}

// NewHandler constructs a Handler.
func NewHandler(bot *tgbotapi.BotAPI, states repository.DialogStateRepository, auth *OAuthManager, mappings repository.CategoryMappingRepository, categories grpcclient.CategoryClient, logger *zap.Logger) *Handler {
	if categories == nil {
		categories = &grpcclient.StaticCategoryClient{}
	}
	return &Handler{bot: bot, states: states, auth: auth, logger: logger, parser: NewMessageParser(), categories: categories, mappings: mappings, matcher: NewCategoryMatcher(mappings), nameMapper: NewCategoryNameMapper(categories), txClient: &grpcclient.FakeTransactionClient{}, report: &grpcclient.FakeReportClient{}, tenants: &grpcclient.FakeTenantClient{}, fmt: ui.NewMessageFormatter()}
}

// WithPreferences allows injecting a preferences repository after construction.
func (h *Handler) WithPreferences(p repository.PreferencesRepository) *Handler {
	h.prefs = p
	return h
}

// WithDrafts allows injecting a draft repository.
func (h *Handler) WithDrafts(d repository.DraftRepository) *Handler {
	h.drafts = d
	return h
}

// WithOperationContexts allows injecting operation context repository.
func (h *Handler) WithOperationContexts(r repository.OperationContextRepository) *Handler {
	h.opCtxs = r
	return h
}

// WithLLM allows injecting LLM category suggester and feature flag.
func (h *Handler) WithLLM(s llm.CategorySuggester, enabled bool) *Handler {
	h.llm = s
	h.llmEnabled = enabled
	return h
}

// WithReportClient allows injecting a report client.
func (h *Handler) WithReportClient(rc grpcclient.ReportClient) *Handler {
	if rc != nil {
		h.report = rc
	}
	return h
}

// WithCategoryClient allows injecting a category client.
func (h *Handler) WithCategoryClient(cc grpcclient.CategoryClient) *Handler {
	if cc != nil {
		h.categories = cc
	}
	return h
}

// WithTransactionClient allows injecting a transaction client.
func (h *Handler) WithTransactionClient(tc grpcclient.TransactionClient) *Handler {
	if tc != nil {
		h.txClient = tc
	}
	return h
}

func (h *Handler) WithAccountClient(client grpcclient.AccountClient) *Handler {
	h.accounts = client
	return h
}

// WithTenantClient allows injecting a tenant client.
func (h *Handler) WithTenantClient(tc grpcclient.TenantClient) *Handler {
	if tc != nil {
		h.tenants = tc
	}
	return h
}

// HandleUpdate processes a single Telegram update.
func (h *Handler) HandleUpdate(ctx context.Context, update tgbotapi.Update) {
	if update.CallbackQuery != nil {
		h.handleCallback(ctx, update)
		return
	}
	if update.Message == nil {
		return
	}

	metrics.IncUpdate()

	// Debug logging for command detection
	if strings.HasPrefix(update.Message.Text, "/") {
		h.logger.Debug("potential command detected",
			zap.String("text", update.Message.Text),
			zap.Bool("is_command", update.Message.IsCommand()),
			zap.Any("entities", update.Message.Entities))
	}

	if update.Message.IsCommand() {
		h.handleCommand(ctx, update)
		return
	}

	// Fallback for commands that start with / but are not recognized as commands
	if strings.HasPrefix(update.Message.Text, "/") {
		h.logger.Warn("command not recognized by IsCommand()",
			zap.String("text", update.Message.Text))
		// Try to handle as command anyway - create a modified update with proper entities
		modifiedUpdate := update
		parts := strings.Fields(update.Message.Text)
		if len(parts) > 0 {
			// Create proper entities for the command
			commandLength := len(parts[0])
			modifiedUpdate.Message.Entities = []tgbotapi.MessageEntity{
				{
					Type:   "bot_command",
					Offset: 0,
					Length: commandLength,
				},
			}
		}
		h.handleCommand(ctx, modifiedUpdate)
		return
	}

	if command := ui.MainMenuCommand(update.Message.Text); command != "" && privateChat(update.Message.Chat, update.Message.From) {
		h.dispatchCommand(ctx, update, command)
		return
	}

	if h.handleAmountEditReply(ctx, update.Message) || h.handleReceiptCorrection(ctx, update.Message) {
		return
	}
	if len(update.Message.Photo) > 0 {
		h.handleReceiptPhoto(ctx, update.Message)
		return
	}
	if h.handleSplitAmount(ctx, update.Message) || h.handlePaymentAmount(ctx, update.Message) {
		return
	}
	rec, _ := h.states.GetState(ctx, update.Message.From.ID)
	if rec != nil {
		switch rec.State {
		case repository.StateWaitingForOAuthEmail:
			h.handleOAuthEmail(ctx, update)
			return
		case repository.StateWaitingForOAuthCode:
			h.handleOAuthCode(ctx, update)
			return
		}
	}

	// Try parse transaction
	parsed, _ := h.parser.ParseMessage(update.Message.Text)
	if parsed != nil && parsed.IsValid {
		// Default currency from preferences if missing
		cur := parsed.Currency
		if cur == "" {
			cur = "RUB"
			if h.prefs != nil {
				if pref, err := h.prefs.GetPreferences(ctx, update.Message.From.ID); err == nil && pref != nil && pref.DefaultCurrency != "" {
					cur = pref.DefaultCurrency
				}
			}
		}
		amt := float64(parsed.Amount.AmountMinor) / 100.0
		sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
		if err == nil && sess != nil {
			// Проверяем, что сессия действительно валидна (токены не истекли)
			if time.Now().After(sess.AccessTokenExpiresAt) {
				h.logger.Warn("Session has expired tokens, user needs to re-authenticate",
					zap.Int64("telegramID", update.Message.From.ID),
					zap.Time("accessTokenExpiresAt", sess.AccessTokenExpiresAt),
					zap.Time("refreshTokenExpiresAt", sess.RefreshTokenExpiresAt))
				// Удаляем невалидную сессию
				if err := h.auth.Logout(ctx, update.Message.From.ID); err != nil {
					h.logger.Error("Failed to logout user with expired tokens",
						zap.Int64("telegramID", update.Message.From.ID),
						zap.Error(err))
				}
				// Продолжаем как будто сессии нет
				sess = nil
			}
		}

		if sess != nil {
			h.logger.Debug("Got valid session for user",
				zap.Int64("telegramID", update.Message.From.ID),
				zap.String("accessToken", sess.AccessToken[:int(math.Min(float64(len(sess.AccessToken)), 10))]+"..."),
				zap.String("refreshToken", sess.RefreshToken[:int(math.Min(float64(len(sess.RefreshToken)), 10))]+"..."),
				zap.Time("accessTokenExpiresAt", sess.AccessTokenExpiresAt),
				zap.Time("refreshTokenExpiresAt", sess.RefreshTokenExpiresAt),
				zap.Time("now", time.Now()),
				zap.Bool("accessTokenExpired", time.Now().After(sess.AccessTokenExpiresAt)),
				zap.Bool("refreshTokenExpired", time.Now().After(sess.RefreshTokenExpiresAt)))
			var catID string
			source := "manual"
			if h.matcher != nil {
				if m, err := h.matcher.FindCategory(ctx, sess.TenantID, parsed.Description); err == nil && m != nil {
					catID = m.CategoryID
					source = "mapping"
				}
			}

			llmProbability := 0.0
			if catID == "" {
				pref, _ := h.prefs.GetPreferences(ctx, update.Message.From.ID)
				locale := ""
				if pref != nil && pref.Language != "" {
					locale = pref.Language
				}

				h.logger.Debug("Calling ListCategories with access token",
					zap.Int64("telegramID", update.Message.From.ID),
					zap.String("accessToken", sess.AccessToken[:int(math.Min(float64(len(sess.AccessToken)), 10))]+"..."),
					zap.String("transactionType", string(parsed.Type)),
					zap.String("locale", locale))
				list, err := h.categories.ListCategories(ctx, sess.TenantID, sess.AccessToken, parsed.Type, locale)
				if err != nil || len(list) == 0 {
					h.logger.Error("Failed to get categories",
						zap.Int64("telegramID", update.Message.From.ID),
						zap.Error(err))
					_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось получить категории", "Failed to load categories")))
					return
				}

				llmFallbackHint := ""
				if h.llmEnabled && h.llm != nil {
					_, _ = h.bot.Request(tgbotapi.NewChatAction(update.Message.Chat.ID, tgbotapi.ChatTyping))
					choices := make([]llm.CategoryOption, 0, len(list))
					for _, c := range list {
						choices = append(choices, llm.CategoryOption{ID: c.ID, Name: c.Name})
					}
					s, llmErr := h.llm.SuggestCategory(ctx, llm.SuggestCategoryRequest{
						Description:     parsed.Description,
						TransactionType: string(parsed.Type),
						Locale:          locale,
						Categories:      choices,
					})
					if llmErr != nil {
						h.logger.Warn("llm suggestion failed", zap.Error(llmErr))
						metrics.IncLLMSuggestion("error")
						llmFallbackHint = llmFailureHint(locale, llmErr, 0)
					} else if s.Probability >= 0.5 {
						catID = s.CategoryID
						source = "llm"
						llmProbability = s.Probability
						metrics.IncLLMSuggestion("applied")
						h.logger.Info("llm category selected", zap.Float64("probability", s.Probability), zap.String("category_id", s.CategoryID))
					} else {
						metrics.IncLLMSuggestion("rejected")
						llmFallbackHint = llmFailureHint(locale, nil, s.Probability)
					}
				}
				if catID == "" {
					opID := uuid.NewString()
					kb := ui.CreateChangeCategoryKeyboard(list, opID)
					if h.opCtxs != nil {
						_ = h.opCtxs.Create(ctx, &repository.OperationContext{
							OpID:                opID,
							TelegramID:          update.Message.From.ID,
							TenantID:            sess.TenantID,
							DescriptionOriginal: strings.TrimSpace(parsed.Description),
							SelectionSource:     "manual",
							TxType:              string(parsed.Type),
							AmountMinor:         parsed.Amount.AmountMinor,
							Currency:            cur,
							OccurredAt:          parsed.OccurredAt,
						})
					}
					_ = h.states.SetState(ctx, update.Message.From.ID, repository.StateWaitingForCategory, map[string]any{
						"type":         string(parsed.Type),
						"amount_minor": parsed.Amount.AmountMinor,
						"currency":     cur,
						"desc":         parsed.Description,
						"occurred_at":  occurredUnix(parsed.OccurredAt),
						"op_id":        opID,
					}, nil)
					text := tr(locale, "Категорию автоматически определить не получилось. Выберите вручную:", "Could not determine category automatically. Choose manually:")
					if llmFallbackHint != "" {
						text += "\n\n" + llmFallbackHint
					}
					msg := tgbotapi.NewMessage(update.Message.Chat.ID, text)
					msg.ReplyMarkup = kb
					sent, _ := h.bot.Send(msg)
					if h.opCtxs != nil && sent.MessageID != 0 {
						_ = h.opCtxs.SetCategoryListMessageID(ctx, opID, sent.MessageID)
					}
					return
				}
			}

			// Have category -> create transaction immediately
			var categoryDisplayName string
			pref, _ := h.prefs.GetPreferences(ctx, update.Message.From.ID)
			locale := "ru"
			if pref != nil && pref.Language != "" {
				locale = pref.Language
			}
			if h.nameMapper != nil {
				if name, err := h.nameMapper.GetCategoryNameByID(ctx, sess.TenantID, sess.AccessToken, catID, parsed.Type, locale); err == nil && name != "" {
					categoryDisplayName = name
				} else {
					categoryDisplayName = catID
				}
			} else {
				categoryDisplayName = catID
			}

			saved, err := h.txClient.CreateTransaction(ctx, &grpcclient.CreateTransactionRequest{
				TenantID:    sess.TenantID,
				RequestKey:  fmt.Sprintf("telegram:%d:%d", update.Message.Chat.ID, update.Message.MessageID),
				Type:        string(parsed.Type),
				AmountMinor: parsed.Amount.AmountMinor,
				Currency:    cur,
				Description: parsed.Description,
				CategoryID:  catID,
				OccurredAt: func() time.Time {
					if parsed.OccurredAt != nil {
						return *parsed.OccurredAt
					}
					return update.Message.Time()
				}(),
			}, sess.AccessToken)

			if err != nil {
				h.logger.Error("Failed to create transaction",
					zap.Int64("telegramID", update.Message.From.ID),
					zap.Error(err))
				_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось сохранить транзакцию", "Failed to save transaction")))
				return
			}

			txID := saved.GetId()
			opID := uuid.NewString()
			if h.opCtxs != nil {
				_ = h.opCtxs.Create(ctx, &repository.OperationContext{
					OpID:                 opID,
					TelegramID:           update.Message.From.ID,
					TenantID:             sess.TenantID,
					TransactionID:        &txID,
					DescriptionOriginal:  strings.TrimSpace(parsed.Description),
					CategoryIDSelected:   &catID,
					CategoryNameSelected: &categoryDisplayName,
					SelectionSource:      source,
					TxType:               string(parsed.Type),
					AmountMinor:          parsed.Amount.AmountMinor,
					Currency:             cur,
					OccurredAt:           parsed.OccurredAt,
				})
			}
			metrics.IncCategorySelected(source)
			metrics.IncTransactionsSaved("ok")

			locale = h.userLocale(ctx, update.Message.From.ID)
			label := tr(locale, "Выбрана категория", "Selected category")
			switch source {
			case "mapping":
				label = tr(locale, "Применено сохраненное сопоставление", "Applied saved mapping")
			case "llm":
				label = fmt.Sprintf(tr(locale, "LLM-подбор категории (уверенность %.0f%%)", "LLM category suggestion (confidence %.0f%%)"), llmProbability*100)
			}
			msg := tgbotapi.NewMessage(update.Message.Chat.ID, fmt.Sprintf("%s %s %.2f %s — %s\n%s: %s",
				tr(locale, "✅ Сохранено:", "✅ Saved:"),
				txTypeLabel(string(parsed.Type), locale), amt, cur, parsed.Description, label, categoryDisplayName))
			msg.Text += accountLine(locale, saved)
			msg.ReplyMarkup = ui.CreatePostSelectionKeyboard(source, opID, locale, parsed.Type == domain.TransactionExpense)
			sent, _ := h.bot.Send(msg)
			if h.opCtxs != nil && sent.MessageID != 0 {
				_ = h.opCtxs.SetConfirmationMessageID(ctx, opID, sent.MessageID)
			}
			return
		}
		// No session; just echo parse
		locale := h.userLocale(ctx, update.Message.From.ID)
		msgText := fmt.Sprintf("%s %s %.2f %s — %s", tr(locale, "Распознано:", "Parsed:"), txTypeLabel(string(parsed.Type), locale), amt, cur, parsed.Description)
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, msgText)
		_, sendErr := h.bot.Send(msg)
		if sendErr != nil {
			h.logger.Error("failed to send parse result", zap.Error(sendErr), zap.String("text", msgText))
		}
		return
	}

	if parsed != nil && !parsed.IsValid {
		// Provide simple validation feedback
		locale := h.userLocale(ctx, update.Message.From.ID)
		msgText := tr(locale, "Не удалось распознать сообщение. Убедитесь, что указана сумма (например: 100 кофе)", "Could not parse the message. Make sure amount is provided (e.g. 100 coffee)")
		if len(parsed.Errors) > 0 {
			// Show first error in a user-friendly way
			msgText = tr(locale, "Ошибка: ", "Error: ") + parsed.Errors[0]
		}
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, msgText)
		_, sendErr := h.bot.Send(msg)
		if sendErr != nil {
			h.logger.Error("failed to send validation error", zap.Error(sendErr), zap.String("text", msgText))
		}
		return
	}
}

func occurredUnix(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	// Time is already in UTC, just convert to Unix timestamp
	return t.Unix()
}

func (h *Handler) userLocale(ctx context.Context, telegramID int64) string {
	if h.prefs == nil {
		return "ru"
	}
	pref, _ := h.prefs.GetPreferences(ctx, telegramID)
	if pref != nil && pref.Language != "" {
		return pref.Language
	}
	return "ru"
}

func txTypeLabel(txType, locale string) string {
	if locale == "en" {
		if txType == "income" {
			return "income"
		}
		return "expense"
	}
	if txType == "income" {
		return "доход"
	}
	return "расход"
}

func tr(locale, ru, en string) string {
	if locale == "en" {
		return en
	}
	return ru
}

func llmFailureHint(locale string, err error, probability float64) string {
	if err == nil {
		return fmt.Sprintf(
			tr(
				locale,
				"Причина: LLM не уверен в автоподборе (уверенность %.0f%%).",
				"Reason: LLM confidence is too low for auto-selection (%.0f%%).",
			),
			probability*100,
		)
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "not configured"):
		return tr(locale, "Причина: LLM не настроен (ключ/API модель).", "Reason: LLM is not configured (API key/model).")
	case strings.Contains(msg, "bad status 401"), strings.Contains(msg, "bad status 403"):
		return tr(locale, "Причина: LLM отклонил авторизацию (проверьте API ключ).", "Reason: LLM authorization failed (check API key).")
	case strings.Contains(msg, "bad status 429"):
		return tr(locale, "Причина: LLM временно перегружен (лимит запросов).", "Reason: LLM is rate-limited at the moment.")
	case strings.Contains(msg, "request failed"), strings.Contains(msg, "context deadline exceeded"):
		return tr(locale, "Причина: LLM временно недоступен по сети или таймаут.", "Reason: LLM is temporarily unavailable due to network/timeout.")
	case strings.Contains(msg, "response decode failed"), strings.Contains(msg, "content json decode failed"), strings.Contains(msg, "empty llm response"):
		return tr(locale, "Причина: LLM вернул ответ в неподдерживаемом формате.", "Reason: LLM returned an unsupported response format.")
	case strings.Contains(msg, "invalid probability"), strings.Contains(msg, "out of allowed list"):
		return tr(locale, "Причина: LLM вернул некорректный результат подбора.", "Reason: LLM returned an invalid category suggestion.")
	default:
		return tr(locale, "Причина: ошибка LLM, выберите категорию вручную.", "Reason: LLM error, please choose category manually.")
	}
}

func (h *Handler) handleCallback(ctx context.Context, update tgbotapi.Update) {
	cb := update.CallbackQuery
	if cb == nil {
		return
	}
	data := cb.Data
	if strings.HasPrefix(data, "assets:") {
		h.handleAssetCallback(ctx, cb)
		return
	}
	if strings.HasPrefix(data, "menu:") || strings.HasPrefix(data, "help:") {
		h.handleMenuCallback(ctx, cb)
		return
	}
	if strings.HasPrefix(data, "edit:") {
		h.handleAmountEditCallback(ctx, cb)
		return
	}
	if strings.HasPrefix(data, "rc:") {
		h.handlePhotoCallback(ctx, cb)
		return
	}
	if strings.HasPrefix(data, "sp:") {
		h.handleSplitCallback(ctx, cb)
		return
	}
	if strings.HasPrefix(data, "pay:") {
		h.handlePaymentCallback(ctx, cb)
		return
	}
	if strings.HasPrefix(data, "acct:") {
		h.handleAccountCallback(ctx, cb)
		return
	}

	if strings.HasPrefix(data, "v1:remember:") {
		opID := strings.TrimPrefix(data, "v1:remember:")
		h.handleRememberCallback(ctx, cb, opID)
		return
	}
	if strings.HasPrefix(data, "v1:forget:") {
		opID := strings.TrimPrefix(data, "v1:forget:")
		h.handleForgetCallback(ctx, cb, opID)
		return
	}
	if strings.HasPrefix(data, "v1:change:") {
		opID := strings.TrimPrefix(data, "v1:change:")
		h.handleChangeCallback(ctx, cb, opID)
		return
	}
	if strings.HasPrefix(data, "v2:cat:") {
		parts := strings.Split(data, ":")
		if len(parts) == 4 {
			op, okOp := ui.ExpandID(parts[2])
			cat, okCat := ui.ExpandID(parts[3])
			if okOp && okCat {
				h.handleCategorySelectV1(ctx, cb, cat+":"+op)
				return
			}
		}
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, ""))
		return
	}
	if strings.HasPrefix(data, "v1:cat_select:") {
		h.handleCategorySelectV1(ctx, cb, strings.TrimPrefix(data, "v1:cat_select:"))
		return
	}

	if strings.HasPrefix(data, "cat:") {
		locale := h.userLocale(ctx, cb.From.ID)
		categoryName := strings.TrimPrefix(data, "cat:")
		rec, _ := h.states.GetState(ctx, cb.From.ID)
		if rec == nil || rec.Context == nil {
			_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет контекста", "No context")))
			return
		}

		// Get session for tenant and access token
		sess, err := h.auth.GetSession(ctx, cb.From.ID)
		if err != nil || sess == nil {
			_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет сессии", "No session")))
			return
		}

		// Determine transaction type from context
		typeStr, _ := rec.Context["type"].(string)
		var transactionType domain.TransactionType
		if typeStr == "income" {
			transactionType = domain.TransactionIncome
		} else {
			transactionType = domain.TransactionExpense
		}

		// Map category name to ID
		categoryID, err := h.nameMapper.GetCategoryIDByName(ctx, sess.TenantID, sess.AccessToken, categoryName, transactionType, locale)
		if err != nil || categoryID == "" {
			_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Категория не найдена", "Category not found")))
			return
		}

		if opID, ok := rec.Context["op_id"].(string); ok && opID != "" && h.opCtxs != nil {
			h.handleCategorySelectV1(ctx, cb, categoryID+":"+opID)
			return
		}
		rec.Context["category_id"] = categoryID
		// Create transaction immediately
		var amountMinor int64
		switch v := rec.Context["amount_minor"].(type) {
		case float64:
			amountMinor = int64(v)
		case int64:
			amountMinor = v
		case int:
			amountMinor = int64(v)
		}
		currency, _ := rec.Context["currency"].(string)
		desc, _ := rec.Context["desc"].(string)

		// Create transaction immediately
		saved, err := h.txClient.CreateTransaction(ctx, &grpcclient.CreateTransactionRequest{
			TenantID:    sess.TenantID,
			Type:        typeStr,
			AmountMinor: amountMinor,
			Currency:    currency,
			Description: desc,
			CategoryID:  categoryID,
			OccurredAt:  time.Now(), // Use current time as fallback
		}, sess.AccessToken)

		if err != nil {
			h.logger.Error("Failed to create transaction",
				zap.Int64("telegramID", cb.From.ID),
				zap.Error(err))
			_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Ошибка", "Error")))
			_, _ = h.bot.Send(tgbotapi.NewMessage(cb.Message.Chat.ID, tr(locale, "Не удалось сохранить транзакцию", "Failed to save transaction")))
			_ = h.states.ClearState(ctx, cb.From.ID)
			return
		}

		// Cleanup draft if present
		if h.drafts != nil {
			if dID, ok := rec.Context["draft_id"].(string); ok && dID != "" {
				_ = h.drafts.Delete(ctx, dID)
			}
		}

		// Clear state and send success message
		_ = h.states.ClearState(ctx, cb.From.ID)
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Сохранено", "Saved")))
		msg := tgbotapi.NewMessage(cb.Message.Chat.ID, fmt.Sprintf("%s %s %.2f %s — %s (%s: %s)",
			tr(locale, "✅ Сохранено:", "✅ Saved:"),
			txTypeLabel(typeStr, locale),
			float64(amountMinor)/100.0,
			currency,
			desc,
			tr(locale, "категория", "category"),
			categoryName,
		)+accountLine(locale, saved))
		opID := uuid.NewString()
		if h.opCtxs != nil {
			txID := saved.GetId()
			op := &repository.OperationContext{OpID: opID, TelegramID: cb.From.ID, TenantID: sess.TenantID, TransactionID: &txID,
				DescriptionOriginal: desc, CategoryIDSelected: &categoryID, CategoryNameSelected: &categoryName, SelectionSource: "manual", TxType: typeStr, AmountMinor: amountMinor, Currency: currency}
			if err := h.opCtxs.Create(ctx, op); err == nil {
				msg.ReplyMarkup = ui.CreatePostSelectionKeyboard("manual", opID, locale, op.TxType == "expense")
			}
		}
		sent, _ := h.bot.Send(msg)
		if h.opCtxs != nil && sent.MessageID != 0 {
			_ = h.opCtxs.SetConfirmationMessageID(ctx, opID, sent.MessageID)
		}
		metrics.IncTransactionsSaved("ok")
		return
	}
	if strings.HasPrefix(data, "lang:") || strings.HasPrefix(data, "cur:") || strings.HasPrefix(data, "tenant:") {
		h.handleSettingChoice(ctx, cb)
	}
}

func (h *Handler) handleCommand(ctx context.Context, update tgbotapi.Update) {
	h.dispatchCommand(ctx, update, update.Message.Command())
}

func (h *Handler) dispatchCommand(ctx context.Context, update tgbotapi.Update, command string) {
	switch command {
	case "start", "menu":
		h.handleStart(ctx, update)
	case "login":
		h.startLogin(ctx, update)
	case "register":
		h.startRegister(ctx, update)
	case "logout":
		h.handleLogout(ctx, update)
	case "map":
		h.handleMap(ctx, update)
	case "unmap":
		h.handleUnmap(ctx, update)
	case "assets":
		h.showAssets(ctx, update.Message)
	case "payments":
		h.showTodayPayments(ctx, update.Message)
	case "settings", "accounts", "categories", "language", "currency", "switch_tenant":
		m := update.Message
		if command == "categories" || command == "language" || command == "currency" || privateChat(m.Chat, m.From) {
			h.showMenuPage(ctx, m.From.ID, m.Chat.ID, 0, command)
		} else {
			_, _ = h.bot.Send(tgbotapi.NewMessage(m.Chat.ID, tr(h.userLocale(ctx, m.From.ID), "Откройте настройки в личном чате.", "Open settings in a private chat.")))
		}
	case "stats":
		h.handleStats(ctx, update)
	case "top_categories":
		h.handleTopCategories(ctx, update)
	case "recent":
		h.handleRecent(ctx, update)
	case "export":
		h.handleExport(ctx, update)
	case "create_category":
		h.handleCreateCategory(ctx, update)
	case "rename_category":
		h.handleRenameCategory(ctx, update)
	case "delete_category":
		h.handleDeleteCategory(ctx, update)
	case "profile":
		h.handleProfile(ctx, update)
	case "help":
		m := update.Message
		h.showMenuPage(ctx, m.From.ID, m.Chat.ID, 0, "help:"+strings.TrimSpace(m.CommandArguments()))
	case "cancel":
		h.handleCancel(ctx, update)
	default:
		locale := h.userLocale(ctx, update.Message.From.ID)
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Неизвестная команда. Используйте /help для получения справки.", "Unknown command. Use /help for details."))
		_, err := h.bot.Send(msg)
		if err != nil {
			h.logger.Error("failed to send unknown command message", zap.Error(err))
		}
	}
}

func (h *Handler) handleRememberCallback(ctx context.Context, cb *tgbotapi.CallbackQuery, opID string) {
	locale := h.userLocale(ctx, cb.From.ID)
	if h.opCtxs == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Недоступно", "Unavailable")))
		return
	}
	op, err := h.opCtxs.Get(ctx, opID)
	if err != nil || op.CategoryIDSelected == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Контекст не найден", "Context not found")))
		return
	}
	m := &repository.CategoryMapping{
		ID:         uuid.NewString(),
		TenantID:   op.TenantID,
		Keyword:    strings.TrimSpace(op.DescriptionOriginal),
		CategoryID: *op.CategoryIDSelected,
		Priority:   0,
	}
	if err := h.mappings.AddMapping(ctx, m); err != nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Ошибка", "Error")))
		return
	}
	metrics.IncMappingMutation("remember")
	_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Запомнил", "Remembered")))
	if cb.Message != nil {
		edit := tgbotapi.NewEditMessageReplyMarkup(cb.Message.Chat.ID, cb.Message.MessageID, ui.CreatePostSelectionKeyboard("mapping", opID, locale, op.TxType == "expense"))
		_, _ = h.bot.Request(edit)
		categoryName := ""
		if op.CategoryNameSelected != nil {
			categoryName = *op.CategoryNameSelected
		} else if op.CategoryIDSelected != nil {
			categoryName = *op.CategoryIDSelected
		}
		confirm := tgbotapi.NewMessage(cb.Message.Chat.ID, fmt.Sprintf(tr(locale, "Запомнил сопоставление: \"%s\" -> \"%s\".", "Saved mapping: \"%s\" -> \"%s\"."), strings.TrimSpace(op.DescriptionOriginal), categoryName))
		confirm.ReplyMarkup = ui.CreatePostSelectionKeyboard("mapping", opID, locale, op.TxType == "expense")
		_, _ = h.bot.Send(confirm)
	}
}

func (h *Handler) handleForgetCallback(ctx context.Context, cb *tgbotapi.CallbackQuery, opID string) {
	locale := h.userLocale(ctx, cb.From.ID)
	if h.opCtxs == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Недоступно", "Unavailable")))
		return
	}
	op, err := h.opCtxs.Get(ctx, opID)
	if err != nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Контекст не найден", "Context not found")))
		return
	}
	if err := h.mappings.RemoveMapping(ctx, op.TenantID, strings.TrimSpace(op.DescriptionOriginal)); err != nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Ошибка", "Error")))
		return
	}
	metrics.IncMappingMutation("forget")
	_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Забыл", "Forgotten")))
	if cb.Message != nil {
		edit := tgbotapi.NewEditMessageReplyMarkup(cb.Message.Chat.ID, cb.Message.MessageID, ui.CreatePostSelectionKeyboard("manual", opID, locale, op.TxType == "expense"))
		_, _ = h.bot.Request(edit)
		categoryName := ""
		if op.CategoryNameSelected != nil {
			categoryName = *op.CategoryNameSelected
		} else if op.CategoryIDSelected != nil {
			categoryName = *op.CategoryIDSelected
		}
		confirm := tgbotapi.NewMessage(cb.Message.Chat.ID, fmt.Sprintf(tr(locale, "Удалил сопоставление: \"%s\" -> \"%s\".", "Removed mapping: \"%s\" -> \"%s\"."), strings.TrimSpace(op.DescriptionOriginal), categoryName))
		confirm.ReplyMarkup = ui.CreatePostSelectionKeyboard("manual", opID, locale, op.TxType == "expense")
		_, _ = h.bot.Send(confirm)
	}
}

func (h *Handler) handleChangeCallback(ctx context.Context, cb *tgbotapi.CallbackQuery, opID string) {
	locale := h.userLocale(ctx, cb.From.ID)
	if h.opCtxs == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Недоступно", "Unavailable")))
		return
	}
	op, err := h.opCtxs.Get(ctx, opID)
	if err != nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Контекст не найден", "Context not found")))
		return
	}
	sess, err := h.auth.GetSession(ctx, cb.From.ID)
	if err != nil || sess == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет сессии", "No session")))
		return
	}
	if op.TelegramID != cb.From.ID || op.TenantID != sess.TenantID {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Операция недоступна", "Transaction unavailable")))
		return
	}
	txType := domain.TransactionExpense
	if op.TxType == "income" {
		txType = domain.TransactionIncome
	}
	list, err := h.categories.ListCategories(ctx, op.TenantID, sess.AccessToken, txType, locale)
	if err != nil || len(list) == 0 {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет категорий", "No categories")))
		return
	}
	msg := tgbotapi.NewMessage(cb.Message.Chat.ID, tr(locale, "Выберите новую категорию:", "Choose a new category:"))
	msg.ReplyMarkup = ui.CreateChangeCategoryKeyboard(list, opID)
	sent, _ := h.bot.Send(msg)
	if sent.MessageID != 0 {
		_ = h.opCtxs.SetCategoryListMessageID(ctx, opID, sent.MessageID)
	}
	_ = h.states.SetState(ctx, cb.From.ID, repository.StateWaitingForCategory, map[string]any{
		"op_id": opID,
	}, nil)
	_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Выберите категорию", "Choose a category")))
}

func (h *Handler) handleCategorySelectV1(ctx context.Context, cb *tgbotapi.CallbackQuery, payload string) {
	locale := h.userLocale(ctx, cb.From.ID)
	if h.opCtxs == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Недоступно", "Unavailable")))
		return
	}
	parts := strings.Split(payload, ":")
	categoryID := parts[0]
	opID := ""
	if len(parts) > 1 {
		opID = parts[1]
	}
	if opID == "" {
		rec, _ := h.states.GetState(ctx, cb.From.ID)
		if rec != nil && rec.Context != nil {
			if s, ok := rec.Context["op_id"].(string); ok {
				opID = s
			}
		}
	}
	if opID == "" {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет контекста", "No context")))
		return
	}
	op, err := h.opCtxs.Get(ctx, opID)
	if err != nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет контекста", "No context")))
		return
	}
	sess, err := h.auth.GetSession(ctx, cb.From.ID)
	if err != nil || sess == nil {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Нет сессии", "No session")))
		return
	}
	if op.TelegramID != cb.From.ID || op.TenantID != sess.TenantID {
		_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Операция недоступна", "Transaction unavailable")))
		return
	}
	txType := domain.TransactionExpense
	if op.TxType == "income" {
		txType = domain.TransactionIncome
	}
	categoryName := categoryID
	if h.nameMapper != nil {
		if n, err := h.nameMapper.GetCategoryNameByID(ctx, op.TenantID, sess.AccessToken, categoryID, txType, locale); err == nil && n != "" {
			categoryName = n
		}
	}
	var saved *pb.Transaction
	if op.TransactionID == nil || *op.TransactionID == "" {
		saved, err = h.txClient.CreateTransaction(ctx, &grpcclient.CreateTransactionRequest{
			TenantID:    op.TenantID,
			RequestKey:  "telegram-op:" + opID,
			Type:        op.TxType,
			AmountMinor: op.AmountMinor,
			Currency:    op.Currency,
			Description: op.DescriptionOriginal,
			CategoryID:  categoryID,
			OccurredAt: func() time.Time {
				if op.OccurredAt != nil {
					return *op.OccurredAt
				}
				return op.CreatedAt
			}(),
		}, sess.AccessToken)
		if err != nil {
			_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Ошибка", "Error")))
			return
		}
		_ = h.opCtxs.SetTransactionID(ctx, opID, saved.GetId())
	} else {
		saved, err = h.txClient.UpdateTransactionCategory(ctx, op.TenantID, *op.TransactionID, categoryID, sess.AccessToken)
		if err != nil {
			_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Ошибка", "Error")))
			return
		}
	}

	_ = h.opCtxs.UpdateSelection(ctx, opID, categoryID, categoryName, "manual")
	if op.CategoryListMessageID != nil && cb.Message != nil {
		del := tgbotapi.NewDeleteMessage(cb.Message.Chat.ID, *op.CategoryListMessageID)
		if _, err := h.bot.Request(del); err != nil {
			h.logger.Warn("failed to delete category list message", zap.Error(err))
		}
	}

	var txt string
	if op.TransactionID == nil || *op.TransactionID == "" {
		txt = fmt.Sprintf(
			"%s %s %.2f %s — %s\n%s: %s",
			tr(locale, "✅ Сохранено:", "✅ Saved:"),
			txTypeLabel(op.TxType, locale),
			float64(op.AmountMinor)/100.0,
			op.Currency,
			op.DescriptionOriginal,
			tr(locale, "Выбрана категория", "Selected category"),
			categoryName,
		)
	} else {
		txt = fmt.Sprintf(
			"%s %.2f %s — %s\n%s: %s",
			txTypeLabel(op.TxType, locale),
			float64(saved.GetAmount().GetMinorUnits())/100.0,
			saved.GetAmount().GetCurrencyCode(),
			saved.GetComment(),
			tr(locale, "Категория обновлена", "Category updated"),
			categoryName,
		)
	}
	msg := tgbotapi.NewMessage(cb.Message.Chat.ID, h.receiptDetails(ctx, sess, saved, locale, txt))
	msg.ReplyMarkup = ui.CreatePostSelectionKeyboard("manual", opID, locale, op.TxType == "expense")
	sent, _ := h.bot.Send(msg)
	if sent.MessageID != 0 {
		_ = h.opCtxs.SetConfirmationMessageID(ctx, opID, sent.MessageID)
	}
	_ = h.states.ClearState(ctx, cb.From.ID)
	_, _ = h.bot.Request(tgbotapi.NewCallback(cb.ID, tr(locale, "Готово", "Done")))
}

func (h *Handler) handleCancel(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	_ = h.states.ClearState(ctx, update.Message.From.ID)
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Текущая операция отменена", "Current operation canceled")))
}

func (h *Handler) startLogin(ctx context.Context, update tgbotapi.Update) {
	_ = h.states.SetState(ctx, update.Message.From.ID, repository.StateWaitingForOAuthEmail, nil, nil)
	locale := h.userLocale(ctx, update.Message.From.ID)
	msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Введите email для авторизации через OAuth:", "Enter email for OAuth login:"))
	_, err := h.bot.Send(msg)
	if err != nil {
		h.logger.Error("failed to send OAuth login email prompt", zap.Error(err))
	}
}

func (h *Handler) handleOAuthEmail(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	email := strings.TrimSpace(update.Message.Text)

	// Простая валидация email на стороне клиента
	if !isValidEmail(email) {
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Неверный формат email. Пожалуйста, введите корректный email адрес.\n\nПример: user@example.com", "Invalid email format. Please enter a valid email.\n\nExample: user@example.com"))
		_, _ = h.bot.Send(msg)
		return
	}

	// Generate OAuth auth link
	userAgent := "TelegramBot/1.0"
	ipAddress := "127.0.0.1" // In real implementation, get from request context

	authURL, authToken, expiresAt, err := h.auth.GenerateAuthLink(ctx, update.Message.From.ID, email, userAgent, ipAddress)
	if err != nil {
		errorMsg := GetUserFriendlyError(err)
		if IsRetryableError(err) {
			errorMsg += tr(locale, "\n\nПопробуйте снова через несколько секунд.", "\n\nPlease try again in a few seconds.")
		} else {
			errorMsg += tr(locale, "\n\nПопробуйте снова /login", "\n\nTry again with /login")
		}
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, errorMsg)
		_, _ = h.bot.Send(msg)
		return
	}

	// Store auth token in context for later verification
	ctxMap := map[string]any{
		"email":     email,
		"authToken": authToken,
		"expiresAt": expiresAt,
	}
	_ = h.states.SetState(ctx, update.Message.From.ID, repository.StateWaitingForOAuthCode, ctxMap, nil)

	// Send auth link to user
	authMessage := fmt.Sprintf(tr(locale, "Для авторизации перейдите по ссылке:\n%s\n\nПосле авторизации введите код подтверждения, который появится на странице.", "Open this link to authorize:\n%s\n\nAfter that enter the verification code from the page."), authURL)
	msg := tgbotapi.NewMessage(update.Message.Chat.ID, authMessage)
	_, _ = h.bot.Send(msg)
}

func (h *Handler) handleOAuthCode(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	rec, _ := h.states.GetState(ctx, update.Message.From.ID)
	if rec == nil || rec.Context == nil {
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Начните с /login", "Start with /login"))
		_, _ = h.bot.Send(msg)
		return
	}

	authToken, _ := rec.Context["authToken"].(string)
	verificationCode := strings.TrimSpace(update.Message.Text)

	h.logger.Info("User entered verification code",
		zap.Int64("telegramID", update.Message.From.ID),
		zap.String("verificationCode", verificationCode),
		zap.String("authToken", authToken))

	if err := h.auth.VerifyAuthCode(ctx, update.Message.From.ID, authToken, verificationCode); err != nil {
		errorMsg := GetUserFriendlyError(err)
		if IsRetryableError(err) {
			errorMsg += tr(locale, "\n\nПопробуйте снова через несколько секунд.", "\n\nPlease try again in a few seconds.")
		} else {
			errorMsg += tr(locale, "\n\nПопробуйте снова /login", "\n\nTry again with /login")
		}
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, errorMsg)
		_, _ = h.bot.Send(msg)
		return
	}

	_ = h.states.ClearState(ctx, update.Message.From.ID)
	if privateChat(update.Message.Chat, update.Message.From) {
		h.sendMainMenu(update.Message.Chat.ID, locale)
		return
	}
	msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Вы вошли в бюджет.", "Signed in."))
	_, _ = h.bot.Send(msg)
}

func (h *Handler) handleLogout(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	_ = h.auth.Logout(ctx, update.Message.From.ID)
	msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Вы вышли из бюджета. Войти снова — /login", "Signed out. Sign in again with /login"))
	msg.ReplyMarkup = tgbotapi.NewRemoveKeyboard(false)
	_, _ = h.bot.Send(msg)
}

// getSessionWithErrorHandling получает сессию пользователя с понятной обработкой ошибок
func (h *Handler) getSessionWithErrorHandling(ctx context.Context, chatID int64, userID int64) (*repository.UserSession, bool) {
	locale := h.userLocale(ctx, userID)
	session, err := h.auth.GetSession(ctx, userID)
	if err != nil {
		errorMsg := GetUserFriendlyError(err)
		if errorMsg == "" {
			errorMsg = tr(locale, "Требуется авторизация", "Authorization required")
		}
		errorMsg += tr(locale, "\n\nВыполните вход: /login", "\n\nPlease login: /login")
		msg := tgbotapi.NewMessage(chatID, errorMsg)
		_, _ = h.bot.Send(msg)
		return nil, false
	}
	return session, true
}

// Registration is not supported in OAuth flow - users should register through the web interface
func (h *Handler) startRegister(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	msg := tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Регистрация через бота не поддерживается. Пожалуйста, зарегистрируйтесь через веб-интерфейс.", "Registration in bot is not supported. Please register in the web interface."))
	_, _ = h.bot.Send(msg)
}

func (h *Handler) handleMap(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	parts := strings.SplitN(strings.TrimSpace(update.Message.CommandArguments()), "=", 2)
	args := strings.TrimSpace(update.Message.CommandArguments())
	if args == "--all" {
		sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
		if err != nil {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
			return
		}
		items, err := h.mappings.ListMappings(ctx, sess.TenantID)
		if err != nil {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось получить сопоставления", "Failed to load mappings")))
			return
		}
		if len(items) == 0 {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сопоставлений нет", "No mappings")))
			return
		}

		var b strings.Builder
		for _, m := range items {
			// Try to get category name by ID
			categoryName, err := h.nameMapper.GetCategoryNameByID(ctx, sess.TenantID, sess.AccessToken, m.CategoryID, domain.TransactionExpense, locale)
			if err != nil || categoryName == "" {
				// Fallback to ID if name not found
				fmt.Fprintf(&b, "%s = %s\n", m.Keyword, m.CategoryID)
			} else {
				fmt.Fprintf(&b, "%s = %s\n", m.Keyword, categoryName)
			}
		}
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, b.String()))
		return
	}
	if len(parts) == 1 {
		// show mapping for keyword
		keyword := strings.TrimSpace(parts[0])
		if keyword == "" {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /map слово = название_категории", "Format: /map keyword = category_name")))
			return
		}
		sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
		if err != nil {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
			return
		}
		m, err := h.mappings.FindMapping(ctx, sess.TenantID, keyword)
		if err != nil || m == nil {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сопоставление не найдено", "Mapping not found")))
			return
		}

		// Try to get category name by ID
		categoryName, err := h.nameMapper.GetCategoryNameByID(ctx, sess.TenantID, sess.AccessToken, m.CategoryID, domain.TransactionExpense, locale)
		if err != nil || categoryName == "" {
			// Fallback to ID if name not found
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, fmt.Sprintf("%s = %s", m.Keyword, m.CategoryID)))
		} else {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, fmt.Sprintf("%s = %s", m.Keyword, categoryName)))
		}
		return
	}
	if len(parts) == 2 {
		keyword := strings.TrimSpace(parts[0])
		categoryName := strings.TrimSpace(parts[1])
		if keyword == "" || categoryName == "" {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /map слово = название_категории", "Format: /map keyword = category_name")))
			return
		}
		sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
		if err != nil {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
			return
		}

		// Map category name to ID
		categoryID, err := h.nameMapper.GetCategoryIDByName(ctx, sess.TenantID, sess.AccessToken, categoryName, domain.TransactionExpense, locale)
		if err != nil || categoryID == "" {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Категория не найдена", "Category not found")))
			return
		}

		id := uuid.NewString()
		if err := h.mappings.AddMapping(ctx, &repository.CategoryMapping{ID: id, TenantID: sess.TenantID, Keyword: keyword, CategoryID: categoryID, Priority: 0}); err != nil {
			_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось сохранить сопоставление", "Failed to save mapping")))
			return
		}
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сопоставление сохранено", "Mapping saved")))
		return
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /map слово = название_категории", "Format: /map keyword = category_name")))
}

func (h *Handler) handleUnmap(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	keyword := strings.TrimSpace(update.Message.CommandArguments())
	if keyword == "" {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /unmap слово", "Format: /unmap keyword")))
		return
	}
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	if err := h.mappings.RemoveMapping(ctx, sess.TenantID, keyword); err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось удалить сопоставление", "Failed to remove mapping")))
		return
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сопоставление удалено", "Mapping removed")))
}

func (h *Handler) handleStats(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	h.logger.Debug("handleStats called",
		zap.Int64("userID", update.Message.From.ID),
		zap.String("commandArgs", update.Message.CommandArguments()))

	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		h.logger.Warn("handleStats: no session found",
			zap.Int64("userID", update.Message.From.ID),
			zap.Error(err))
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}

	// Current month (overridden by optional arg)
	now := time.Now()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	to := from.AddDate(0, 1, -1)
	if arg := strings.TrimSpace(update.Message.CommandArguments()); arg != "" {
		if arg == "week" {
			wd := int(now.Weekday())
			if wd == 0 {
				wd = 7
			}
			from = time.Date(now.Year(), now.Month(), now.Day()-(wd-1), 0, 0, 0, 0, now.Location())
			to = from.AddDate(0, 0, 6)
		} else if len(arg) == 7 {
			var y, m int
			if _, e := fmt.Sscanf(arg, "%d-%d", &y, &m); e == nil && m >= 1 && m <= 12 {
				from = time.Date(y, time.Month(m), 1, 0, 0, 0, 0, now.Location())
				to = from.AddDate(0, 1, -1)
			}
		}
	}

	h.logger.Debug("handleStats: calling GetStats",
		zap.Time("from", from),
		zap.Time("to", to))

	st, err := h.report.GetStats(ctx, sess.TenantID, from, to, sess.AccessToken, locale)
	if err != nil {
		h.logger.Error("handleStats: GetStats failed",
			zap.String("tenantID", sess.TenantID),
			zap.Time("from", from),
			zap.Time("to", to),
			zap.Error(err))
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось получить статистику", "Failed to load statistics")))
		return
	}

	h.logger.Debug("handleStats: GetStats successful",
		zap.String("period", st.Period),
		zap.Int64("totalIncome", st.TotalIncome),
		zap.Int64("totalExpense", st.TotalExpense),
		zap.String("currency", st.Currency))

	msg := tgbotapi.NewMessage(update.Message.Chat.ID, h.fmt.FormatStats(st, locale))
	if privateChat(update.Message.Chat, update.Message.From) && update.Message.IsCommand() {
		// An old /stats keyboard button doubles as an upgrade path.
		msg.ReplyMarkup = ui.CreateMainMenuKeyboard(locale)
	}
	_, _ = h.bot.Send(msg)
}

func (h *Handler) handleTopCategories(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	now := time.Now()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	to := from.AddDate(0, 1, -1)
	limit := 5
	if arg := strings.TrimSpace(update.Message.CommandArguments()); arg != "" {
		parts := strings.Fields(arg)
		for _, p := range parts {
			if p == "week" {
				wd := int(now.Weekday())
				if wd == 0 {
					wd = 7
				}
				from = time.Date(now.Year(), now.Month(), now.Day()-(wd-1), 0, 0, 0, 0, now.Location())
				to = from.AddDate(0, 0, 6)
				continue
			}
			if len(p) == 7 {
				var y, m int
				if _, e := fmt.Sscanf(p, "%d-%d", &y, &m); e == nil && m >= 1 && m <= 12 {
					from = time.Date(y, time.Month(m), 1, 0, 0, 0, 0, now.Location())
					to = from.AddDate(0, 1, -1)
					continue
				}
			}
			if v, e := fmt.Sscanf(p, "%d", &limit); e == nil && v >= 0 {
				// limit parsed via Sscanf above; ensure sensible bounds
				if limit <= 0 {
					limit = 5
				}
				if limit > 50 {
					limit = 50
				}
			}
		}
	}
	items, err := h.report.TopCategories(ctx, sess.TenantID, from, to, limit, sess.AccessToken, locale)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось получить топ категорий", "Failed to load top categories")))
		return
	}
	if len(items) == 0 {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Нет данных", "No data")))
		return
	}
	var b strings.Builder
	b.WriteString(tr(locale, "Топ категорий:\n", "Top categories:\n"))
	for i, it := range items {
		fmt.Fprintf(&b, "%d) %s — %s\n", i+1, it.Name, ui.Money(it.SumMinor, it.Currency, locale))
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, b.String()))
}

func (h *Handler) handleRecent(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	limit := 10
	if arg := strings.TrimSpace(update.Message.CommandArguments()); arg != "" {
		var parsed int
		if _, e := fmt.Sscanf(arg, "%d", &parsed); e == nil {
			if parsed > 0 && parsed <= 100 {
				limit = parsed
			}
		}
	}
	txs, err := h.txClient.ListRecent(ctx, sess.TenantID, limit, sess.AccessToken)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось получить последние транзакции", "Failed to load recent transactions")))
		return
	}
	if len(txs) == 0 {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "В этом бюджете пока нет операций.", "No transactions in this budget yet.")))
		return
	}
	// Numbered shortcuts keep the edit actions beside the list without repeating each transaction.
	for start := 0; start < len(txs); start += 10 {
		var rows [][]tgbotapi.InlineKeyboardButton
		var b strings.Builder
		b.WriteString(tr(locale, "Последние операции", "Recent transactions"))
		for i, t := range txs[start:min(start+10, len(txs))] {
			number := start + i + 1
			sign := "−"
			if t.GetType() == pb.TransactionType_TRANSACTION_TYPE_INCOME || t.GetRefundOf() != "" {
				sign = "+"
			}
			amount := ui.Money(t.GetAmount().GetMinorUnits(), t.GetAmount().GetCurrencyCode(), locale)
			label := strings.Join(strings.Fields(t.GetComment()), " ")
			if t.GetRefundOf() != "" {
				label = tr(locale, "Возврат · ", "Refund · ") + label
			}
			if runes := []rune(label); len(runes) > 120 {
				label = string(runes[:120]) + "…"
			}
			fmt.Fprintf(&b, "\n%d. %s%s  %s", number, sign, strings.TrimPrefix(amount, "-"), label)
			if privateChat(update.Message.Chat, update.Message.From) && editableAmount(sess, t) {
				if len(rows) == 0 || len(rows[len(rows)-1]) == 5 {
					rows = append(rows, tgbotapi.NewInlineKeyboardRow())
				}
				button := tgbotapi.NewInlineKeyboardButtonData(fmt.Sprintf("✎ %d", number), "edit:recent:"+t.Id)
				rows[len(rows)-1] = append(rows[len(rows)-1], button)
			}
		}
		msg := tgbotapi.NewMessage(update.Message.Chat.ID, b.String())
		if len(rows) > 0 {
			msg.Text += tr(locale, "\n\nЧтобы исправить сумму, выберите номер операции.", "\n\nChoose a number to edit the amount.")
			msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
		}
		if _, err := h.bot.Send(msg); err != nil {
			h.logger.Warn("failed to send recent transactions", zap.Error(err))
			return
		}
	}
}

func (h *Handler) handleExport(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	// Export current month by default; supports args: YYYY-MM|week [limit]
	now := time.Now()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	to := from.AddDate(0, 1, -1)
	limit := 100
	if arg := strings.TrimSpace(update.Message.CommandArguments()); arg != "" {
		parts := strings.Fields(arg)
		for _, p := range parts {
			if p == "week" {
				wd := int(now.Weekday())
				if wd == 0 {
					wd = 7
				}
				from = time.Date(now.Year(), now.Month(), now.Day()-(wd-1), 0, 0, 0, 0, now.Location())
				to = from.AddDate(0, 0, 6)
				continue
			}
			if len(p) == 7 {
				var y, m int
				if _, e := fmt.Sscanf(p, "%d-%d", &y, &m); e == nil && m >= 1 && m <= 12 {
					from = time.Date(y, time.Month(m), 1, 0, 0, 0, 0, now.Location())
					to = from.AddDate(0, 1, -1)
					continue
				}
			}
			var v int
			if _, e := fmt.Sscanf(p, "%d", &v); e == nil {
				if v > 0 && v <= 5000 {
					limit = v
				}
			}
		}
	}
	txs, err := h.txClient.ListForExport(ctx, sess.TenantID, from, to, limit, sess.AccessToken)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось выгрузить транзакции", "Failed to export transactions")))
		return
	}
	var b strings.Builder
	b.WriteString("date,type,amount,currency,category_id,comment\n")
	for _, t := range txs {
		dt := t.GetOccurredAt().AsTime().Format("2006-01-02")
		typ := "expense"
		if t.GetType() == pb.TransactionType_TRANSACTION_TYPE_INCOME {
			typ = "income"
		} else if t.GetRefundOf() != "" {
			typ = "refund"
		}
		amt := float64(t.GetAmount().GetMinorUnits()) / 100.0
		curr := t.GetAmount().GetCurrencyCode()
		fmt.Fprintf(&b, "%s,%s,%.2f,%s,%s,%s\n", dt, typ, amt, curr, t.GetCategoryId(), strings.ReplaceAll(t.GetComment(), ",", " "))
	}
	file := tgbotapi.FileBytes{Name: "export.csv", Bytes: []byte(b.String())}
	msg := tgbotapi.NewDocument(update.Message.Chat.ID, file)
	msg.Caption = tr(locale, "Экспорт за текущий месяц", "Export for current month")
	_, _ = h.bot.Send(msg)
}

func (h *Handler) handleProfile(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, _ := h.auth.GetSession(ctx, update.Message.From.ID)
	pref, _ := h.prefs.GetPreferences(ctx, update.Message.From.ID)
	var b strings.Builder
	b.WriteString(tr(locale, "Профиль:\n", "Profile:\n"))
	if sess != nil {
		fmt.Fprintf(&b, "UserID: %s\nTenantID: %s\n", sess.UserID, sess.TenantID)
	} else {
		b.WriteString(tr(locale, "Не авторизован\n", "Not authorized\n"))
	}
	if pref != nil {
		fmt.Fprintf(&b, "%s: %s\n%s: %s\n", tr(locale, "Язык", "Language"), pref.Language, tr(locale, "Валюта по умолчанию", "Default currency"), pref.DefaultCurrency)
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, b.String()))
}

func (h *Handler) handleCreateCategory(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	args := strings.TrimSpace(update.Message.CommandArguments())
	if args == "" {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /create_category code название", "Format: /create_category code name")))
		return
	}
	parts := strings.Fields(args)
	if len(parts) < 2 {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /create_category code название", "Format: /create_category code name")))
		return
	}
	code := parts[0]
	name := strings.TrimSpace(strings.TrimPrefix(args, code))
	if name == "" {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Укажите название категории", "Provide category name")))
		return
	}
	cat, err := h.categories.CreateCategory(ctx, sess.AccessToken, code, name, locale)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось создать категорию (доступно в сборке withgrpc)", "Failed to create category (available in withgrpc build)")))
		return
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, fmt.Sprintf(tr(locale, "Категория создана: %s (%s)", "Category created: %s (%s)"), cat.Name, cat.ID)))
}

func (h *Handler) handleRenameCategory(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	args := strings.TrimSpace(update.Message.CommandArguments())
	parts := strings.Fields(args)
	if len(parts) < 2 {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /rename_category category_id новое_название", "Format: /rename_category category_id new_name")))
		return
	}
	id := parts[0]
	name := strings.TrimSpace(strings.TrimPrefix(args, id))
	if name == "" {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Укажите новое название", "Provide new name")))
		return
	}
	cat, err := h.categories.UpdateCategoryName(ctx, sess.AccessToken, id, name, locale)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось обновить категорию (доступно в сборке withgrpc)", "Failed to rename category (available in withgrpc build)")))
		return
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, fmt.Sprintf(tr(locale, "Категория обновлена: %s (%s)", "Category updated: %s (%s)"), cat.Name, cat.ID)))
}

func (h *Handler) handleDeleteCategory(ctx context.Context, update tgbotapi.Update) {
	locale := h.userLocale(ctx, update.Message.From.ID)
	sess, err := h.auth.GetSession(ctx, update.Message.From.ID)
	if err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Сначала выполните вход: /login", "Please login first: /login")))
		return
	}
	id := strings.TrimSpace(update.Message.CommandArguments())
	if id == "" {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Формат: /delete_category category_id", "Format: /delete_category category_id")))
		return
	}
	if err := h.categories.DeleteCategory(ctx, sess.AccessToken, id); err != nil {
		_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Не удалось удалить категорию (доступно в сборке withgrpc)", "Failed to delete category (available in withgrpc build)")))
		return
	}
	_, _ = h.bot.Send(tgbotapi.NewMessage(update.Message.Chat.ID, tr(locale, "Категория удалена", "Category deleted")))
}

func (h *Handler) WithReceiptDB(db *sql.DB) { h.receiptDB = db }
