package bot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const linkLifetime = 5 * time.Minute

type webLink struct {
	id       int64
	username string
	expires  time.Time
}

// The single bot instance owns the pending links. A restart expires them.
// Session credentials are only returned by Budget to the bot over gRPC.
type webLinks struct {
	mu      sync.Mutex
	pending map[string]webLink
}

func (l *webLinks) clearLocked(id int64, now time.Time) {
	for key, link := range l.pending {
		if link.id == id || !now.Before(link.expires) {
			delete(l.pending, key)
		}
	}
}

func (l *webLinks) cancel(id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clearLocked(id, time.Now())
}

func (l *webLinks) create(from *tg.User) string {
	var nonce [32]byte
	_, _ = rand.Read(nonce[:]) // Go 1.26 always fills the buffer.
	key := base64.RawURLEncoding.EncodeToString(nonce[:])
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending == nil {
		l.pending = make(map[string]webLink)
	}
	now := time.Now()
	l.clearLocked(from.ID, now)
	l.pending[key] = webLink{from.ID, from.UserName, now.Add(linkLifetime)}
	return key
}

func (l *webLinks) lookup(key string, consume bool) (webLink, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	link, ok := l.pending[key]
	if !ok || !time.Now().Before(link.expires) {
		delete(l.pending, key)
		return webLink{}, false
	}
	if consume {
		delete(l.pending, key)
	}
	return link, true
}

func (h *Handler) startLogin(ctx context.Context, update tg.Update) {
	m := update.Message
	if !privateChat(m.Chat, m.From) {
		return
	}
	locale := h.userLocale(ctx, m.From.ID)
	base, err := url.Parse(h.auth.webBaseURL)
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		_, _ = h.bot.Send(tg.NewMessage(m.Chat.ID, tr(locale, "Сайт Budget сейчас недоступен. Повторите /login позже.", "Budget is unavailable. Try /login again later.")))
		return
	}
	_ = h.states.ClearState(ctx, m.From.ID)
	link := base.JoinPath("oauth", "auth")
	link.RawQuery = url.Values{"lang": {locale}}.Encode()
	// The fragment is not sent in web access logs or link previews.
	link.Fragment = h.links.create(m.From)
	msg := tg.NewMessage(m.Chat.ID, tr(locale,
		"Откройте Budget и подтвердите подключение. Если вы впервые в Budget, войдите через Google. Ссылка действует 5 минут. Не пересылайте её.\n\n/cancel — отменить",
		"Open Budget and confirm the connection. New to Budget? Sign in with Google. The link expires in 5 minutes. Keep it private.\n\n/cancel to cancel"))
	msg.ReplyMarkup = tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonURL(tr(locale, "Подключить Budget", "Connect Budget"), link.String())))
	msg.DisableWebPagePreview = true
	_, _ = h.bot.Send(msg)
}

var grantToken = regexp.MustCompile("^[a-f0-9]{64}$")
var grantCode = regexp.MustCompile("^[0-9]{6}$")

// WebLink is called by the Budget web server. The browser never supplies a
// Telegram ID: the initial private update determines which session is saved.
func (h *Handler) WebLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var input struct {
		Key   string `json:"key"`
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil || len(input.Key) != 43 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	complete := input.Token != "" || input.Code != ""
	if complete && (!grantToken.MatchString(input.Token) || !grantCode.MatchString(input.Code)) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	link, ok := h.links.lookup(input.Key, complete)
	if !ok {
		w.WriteHeader(http.StatusGone)
		return
	}
	if !complete {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"telegramId": strconv.FormatInt(link.id, 10), "username": link.username})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	if err := h.auth.VerifyAuthCode(ctx, link.id, input.Token, input.Code); err != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	locale := h.userLocale(context.WithoutCancel(ctx), link.id)
	h.sendMainMenu(link.id, locale, tr(locale, "Budget подключён.\n\n", "Budget connected.\n\n"))
}
