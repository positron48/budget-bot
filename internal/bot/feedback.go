package bot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dchest/captcha"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"golang.org/x/time/rate"
)

type feedbackChallenge struct {
	answer  string
	expires time.Time
}

type feedbackHandler struct {
	bot    *tg.BotAPI
	chatID int64
	issues *rate.Limiter
	sends  *rate.Limiter

	mu      sync.Mutex
	pending map[string]feedbackChallenge
}

// NewFeedbackHandler handles public feedback proxied by the Budget web server.
// The single recipient and the cost of generating captchas have separate limits.
func NewFeedbackHandler(bot *tg.BotAPI, chatID int64) http.Handler {
	return &feedbackHandler{
		bot: bot, chatID: chatID,
		issues:  rate.NewLimiter(rate.Every(2*time.Second), 15),
		sends:   rate.NewLimiter(rate.Every(20*time.Second), 3),
		pending: make(map[string]feedbackChallenge),
	}
}

func (h *feedbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.chatID <= 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.issue(w, r.URL.Query().Get("lang"))
	case http.MethodPost:
		h.submit(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *feedbackHandler) issue(w http.ResponseWriter, lang string) {
	if !h.issues.Allow() {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	id := rand.Text()
	digits := captcha.RandomDigits(5)
	var image, audio bytes.Buffer
	_, _ = captcha.NewImage(id, digits, 290, 120).WriteTo(&image)
	_, _ = captcha.NewAudio(id, digits, lang).WriteTo(&audio)

	for i := range digits {
		digits[i] += '0'
	}
	now := time.Now()
	h.mu.Lock()
	for key, challenge := range h.pending {
		if !now.Before(challenge.expires) {
			delete(h.pending, key)
		}
	}
	h.pending[id] = feedbackChallenge{string(digits), now.Add(5 * time.Minute)}
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "image": image.Bytes(), "audio": audio.Bytes()})
}

// Consume before comparing so a wrong answer or concurrent retry burns the challenge.
func (h *feedbackHandler) verify(id, answer string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	challenge, ok := h.pending[id]
	delete(h.pending, id)
	return ok && time.Now().Before(challenge.expires) && answer == challenge.answer
}

func (h *feedbackHandler) submit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID      string `json:"id"`
		Answer  string `json:"answer"`
		Message string `json:"message"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil || dec.Decode(new(any)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(input.Message)
	if text == "" || utf8.RuneCountInString(text) > 2000 || input.ID == "" || input.Answer == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !h.verify(input.ID, input.Answer) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	if !h.sends.Allow() {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	msg := tg.NewMessage(h.chatID, "Budget · Обратная связь\n\n"+text)
	msg.DisableWebPagePreview = true
	// Keep user text out of Telegram debug logs and bound this call independently of long polling.
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	client := *h.bot
	client.Debug = false
	client.Client = feedbackClient{ctx, h.bot.Client}
	if _, err := client.Send(msg); err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type feedbackClient struct {
	ctx context.Context
	tg.HTTPClient
}

func (c feedbackClient) Do(req *http.Request) (*http.Response, error) {
	return c.HTTPClient.Do(req.WithContext(c.ctx))
}
