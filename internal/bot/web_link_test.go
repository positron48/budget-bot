package bot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/stretchr/testify/require"
)

func linkFromLastMessage(t *testing.T, api *menuTelegram, lang string) string {
	t.Helper()
	var keyboard tg.InlineKeyboardMarkup
	require.NotEmpty(t, api.messages)
	require.NoError(t, json.Unmarshal([]byte(api.messages[len(api.messages)-1].Get("reply_markup")), &keyboard))
	require.Len(t, keyboard.InlineKeyboard, 1)
	button := keyboard.InlineKeyboard[0][0]
	require.NotNil(t, button.URL)
	u, err := url.Parse(*button.URL)
	require.NoError(t, err)
	require.Equal(t, "/oauth/auth", u.Path)
	require.Equal(t, "lang="+lang, u.RawQuery)
	require.Regexp(t, "^[A-Za-z0-9_-]{43}$", u.Fragment)
	return u.Fragment
}
func webLinkRequest(h *Handler, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.WebLink(w, httptest.NewRequest(http.MethodPost, "/internal/telegram/link", strings.NewReader(body)))
	return w
}
func redeemTestLink(h *Handler, key string) *httptest.ResponseRecorder {
	return webLinkRequest(h, fmt.Sprintf(`{"key":%q,"token":%q,"code":"123456"}`, key, strings.Repeat("a", 64)))
}
func completeLoginForTest(t *testing.T, h *Handler, userID int64) {
	t.Helper()
	var key string
	h.links.mu.Lock()
	for k, link := range h.links.pending {
		if link.id == userID {
			key = k
		}
	}
	h.links.mu.Unlock()
	require.NotEmpty(t, key)
	require.Equal(t, http.StatusNoContent, redeemTestLink(h, key).Code)
}

func TestWebLink(t *testing.T) {
	h, api, _ := newMenuHandler(t)
	h.auth.oauthClient = &fakeOAuthClient{}
	h.auth.webBaseURL = "https://budget.example.test"
	send := func(text string) {
		u := menuUpdate(text)
		u.Message.From.UserName = "budget_owner"
		h.HandleUpdate(t.Context(), u)
	}
	group := menuUpdate("/login")
	group.Message.Chat.ID, group.Message.Chat.Type = -77, "group"
	h.HandleUpdate(t.Context(), group)
	require.Empty(t, h.links.pending)
	send("/login")
	key := linkFromLastMessage(t, api, "ru")
	require.Equal(t, 400, webLinkRequest(h, fmt.Sprintf(`{"key":%q,"telegramId":"32"}`, key)).Code)
	require.Equal(t, 400, webLinkRequest(h, fmt.Sprintf(`{"key":%q,"token":"invalid"}`, key)).Code)
	preview := webLinkRequest(h, fmt.Sprintf(`{"key":%q}`, key))
	require.Equal(t, 200, preview.Code)
	require.JSONEq(t, `{"telegramId":"31","username":"budget_owner"}`, preview.Body.String())
	session, err := h.auth.GetSession(t.Context(), 31)
	require.NoError(t, err)
	require.Equal(t, "family", session.TenantID)
	require.Equal(t, 204, redeemTestLink(h, key).Code)
	require.Equal(t, 410, redeemTestLink(h, key).Code)
	require.Contains(t, api.messages[len(api.messages)-1].Get("text"), "Budget подключён")
	for _, action := range []string{"/cancel", "/logout", "expired"} {
		send("/register")
		key = linkFromLastMessage(t, api, "ru")
		if action == "expired" {
			link := h.links.pending[key]
			link.expires = time.Now().Add(-time.Minute)
			h.links.pending[key] = link
		} else {
			send(action)
		}
		require.Equal(t, 410, redeemTestLink(h, key).Code, action)
	}
}

func TestWebLinkConcurrentRedemption(t *testing.T) {
	h, _, s := newMenuHandler(t)
	h.auth.oauthClient = &fakeOAuthClient{}
	key := h.links.create(&tg.User{ID: s.TelegramID})
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- redeemTestLink(h, key).Code }()
	}
	require.ElementsMatch(t, []int{http.StatusNoContent, http.StatusGone}, []int{<-results, <-results})
}
