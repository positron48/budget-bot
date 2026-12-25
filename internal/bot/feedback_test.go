package bot

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func feedbackRequest(h http.Handler, method, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, "/internal/telegram/feedback?lang=ru", strings.NewReader(body)))
	return w
}

func TestFeedback(t *testing.T) {
	handler, api, _ := newMenuHandler(t)
	h := NewFeedbackHandler(handler.bot, 12345678901).(*feedbackHandler)
	w := feedbackRequest(h, http.MethodGet, "")
	require.Equal(t, 200, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var challenge struct {
		ID           string
		Image, Audio []byte
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &challenge))
	require.Regexp(t, "^[A-Z2-7]{26,64}$", challenge.ID)
	_, err := png.Decode(bytes.NewReader(challenge.Image))
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(challenge.Audio, []byte("RIFF")))
	var fields map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &fields))
	require.Len(t, fields, 3)
	answer := h.pending[challenge.ID].answer
	require.Regexp(t, "^[0-9]{5}$", answer)

	text := "Семейный бюджет\n<b>текст</b> & https://example.test 🙂"
	input := map[string]string{"id": challenge.ID, "answer": answer, "message": " " + text + " "}
	post := func() int {
		body, err := json.Marshal(input)
		require.NoError(t, err)
		return feedbackRequest(h, http.MethodPost, string(body)).Code
	}
	input["chat_id"] = "999"
	require.Equal(t, 400, post())
	delete(input, "chat_id")
	input["message"] = " \n "
	require.Equal(t, 400, post())
	input["message"] = strings.Repeat("ж", 2001)
	require.Equal(t, 400, post())
	input["message"] = " " + text + " "
	require.Empty(t, api.messages)
	require.Equal(t, 204, post())
	require.Equal(t, 422, post())
	require.Len(t, api.messages, 1)
	message := api.messages[0]
	require.Equal(t, "sendMessage", message.Get("method"))
	require.Equal(t, "12345678901", message.Get("chat_id"))
	require.Equal(t, "Budget · Обратная связь\n\n"+text, message.Get("text"))
	require.Empty(t, message.Get("parse_mode"))
	require.Equal(t, "true", message.Get("disable_web_page_preview"))
}

func TestFeedbackRejectsInvalidOrUsedCode(t *testing.T) {
	handler, api, _ := newMenuHandler(t)
	h := NewFeedbackHandler(handler.bot, 31).(*feedbackHandler)
	const valid = `{"id":"test","answer":"01234","message":"hi"}`
	post := func(body string) int { return feedbackRequest(h, http.MethodPost, body).Code }
	require.Equal(t, 422, post(valid))
	h.pending["test"] = feedbackChallenge{"01234", time.Now().Add(-time.Second)}
	require.Equal(t, 422, post(valid))
	h.pending["test"] = feedbackChallenge{"01234", time.Now().Add(time.Minute)}
	require.Equal(t, 422, post(strings.Replace(valid, "01234", "01235", 1)))
	require.Equal(t, 422, post(valid))
	require.Empty(t, api.messages)
	h.pending["test"] = feedbackChallenge{"01234", time.Now().Add(time.Minute)}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- post(valid) }()
	}
	require.ElementsMatch(t, []int{204, 422}, []int{<-results, <-results})
	require.Len(t, api.messages, 1)
}

type unavailableTelegram struct{}

func (unavailableTelegram) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("unavailable")
}

func TestFeedbackUnavailable(t *testing.T) {
	handler, api, _ := newMenuHandler(t)
	for _, id := range []int64{0, -123} {
		h := NewFeedbackHandler(handler.bot, id)
		require.Equal(t, 503, feedbackRequest(h, http.MethodGet, "").Code)
		require.Equal(t, 503, feedbackRequest(h, http.MethodPost, "{}").Code)
	}
	h := NewFeedbackHandler(handler.bot, 31).(*feedbackHandler)
	h.issues = rate.NewLimiter(0, 0)
	require.Equal(t, 429, feedbackRequest(h, http.MethodGet, "").Code)

	handler.bot.Client = unavailableTelegram{}
	const input = `{"id":"test","answer":"01234","message":"hi"}`
	h.pending["test"] = feedbackChallenge{"01234", time.Now().Add(time.Minute)}
	require.Equal(t, 502, feedbackRequest(h, http.MethodPost, input).Code)
	require.Equal(t, 422, feedbackRequest(h, http.MethodPost, input).Code)
	h.sends = rate.NewLimiter(0, 0)
	h.pending["test"] = feedbackChallenge{"01234", time.Now().Add(time.Minute)}
	require.Equal(t, 429, feedbackRequest(h, http.MethodPost, input).Code)
	require.Empty(t, api.messages)
}
