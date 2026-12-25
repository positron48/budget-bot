package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"budget-bot/internal/bot/ui"
	grpcclient "budget-bot/internal/grpc"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	"budget-bot/internal/testutil"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type menuTelegram struct {
	messages []url.Values
	answers  []string
}

func (api *menuTelegram) Do(r *http.Request) (*http.Response, error) {
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	method := path.Base(r.URL.Path)
	response := `{"ok":true,"result":true}`
	switch method {
	case "getMe":
		response = `{"ok":true,"result":{"id":7,"is_bot":true}}`
	case "sendMessage", "editMessageText":
		r.Form.Set("method", method)
		api.messages = append(api.messages, r.Form)
		response = `{"ok":true,"result":{"message_id":21}}`
	case "answerCallbackQuery":
		api.answers = append(api.answers, r.Form.Get("text"))
	default:
		return nil, fmt.Errorf("unexpected Telegram request %s", method)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
}

type balanceClient struct {
	grpcclient.AccountClient // Any other operation would panic.
	accounts                 []*pb.AssetAccount
	err                      error
	calls                    []string
}

func (f *balanceClient) ListAssetAccounts(_ context.Context, tenant, token string) ([]*pb.AssetAccount, error) {
	f.calls = append(f.calls, tenant+"/"+token)
	return f.accounts, f.err
}

func newMenuHandler(t *testing.T) (*Handler, *menuTelegram, *repository.UserSession) {
	t.Helper()
	api := &menuTelegram{}
	client, err := tg.NewBotAPIWithClient("TEST", "http://telegram.invalid/bot%s/%s", api)
	require.NoError(t, err)
	log := zap.NewNop()
	db := testutil.OpenMigratedSQLite(t)
	sessions := repository.NewSQLiteSessionRepository(db)
	s := &repository.UserSession{TelegramID: 31, UserID: "member", TenantID: "family", AccessToken: "token", AccessTokenExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, sessions.SaveSession(t.Context(), s))
	h := NewHandler(client, repository.NewSQLiteDialogStateRepository(db), NewOAuthManager(nil, sessions, log, ""), repository.NewSQLiteCategoryMappingRepository(db), nil, log).
		WithPreferences(repository.NewSQLitePreferencesRepository(db))
	h.WithPayments(&paymentFixture{o: &pb.PaymentOccurrence{Status: "paid"}}, db)
	return h, api, s
}

func menuUpdate(text string) tg.Update {
	return tg.Update{Message: &tg.Message{From: &tg.User{ID: 31}, Chat: &tg.Chat{ID: 31, Type: "private"}, Text: text, MessageID: 21}}
}

func tapMenu(data string) tg.Update {
	m := menuUpdate("").Message
	return tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "tap", Data: data, From: m.From, Message: m}}
}

func TestMenuAndAssetsReadOnly(t *testing.T) {
	h, api, s := newMenuHandler(t)
	ctx := t.Context()
	pref := &repository.UserPreferences{TelegramID: s.TelegramID, Language: "ru", DefaultCurrency: "USD"}
	require.NoError(t, h.prefs.SavePreferences(ctx, pref))
	require.NoError(t, h.states.SetState(ctx, 31, repository.StateWaitingForCategory, map[string]any{"op_id": "pending"}, nil))
	client := &balanceClient{accounts: []*pb.AssetAccount{{Kind: "bank", Name: "Card <A> & B", Note: "never send notes", Balances: []*pb.AssetBalance{
		{Amount: &pb.Money{MinorUnits: 123456, CurrencyCode: "EUR"}, ConfirmedAmount: &pb.Money{MinorUnits: 999999, CurrencyCode: "EUR"}},
		{Amount: &pb.Money{MinorUnits: -1, CurrencyCode: "USD"}},
		{Amount: &pb.Money{CurrencyCode: "RUB"}},
	}}}}
	h.WithAccountClient(client)
	h.HandleUpdate(ctx, menuUpdate("/menu"))
	require.Len(t, api.messages, 1)
	var kb tg.ReplyKeyboardMarkup
	require.NoError(t, json.Unmarshal([]byte(api.messages[0].Get("reply_markup")), &kb))
	require.Equal(t, "💰 Накопления", kb.Keyboard[0][0].Text)
	h.HandleUpdate(ctx, menuUpdate(kb.Keyboard[0][0].Text))
	require.Len(t, api.messages, 2)
	msg := api.messages[1]
	require.Equal(t, "HTML", msg.Get("parse_mode"))
	require.Contains(t, msg.Get("text"), "Card &lt;A&gt; &amp; B · 1 234,56 EUR / -0,01 USD")
	require.NotContains(t, msg.Get("text"), "RUB")
	require.NotContains(t, msg.Get("text"), "9 999,99")
	require.NotContains(t, msg.Get("text"), "never send")
	require.Equal(t, []string{"family/token"}, client.calls)
	var nav tg.InlineKeyboardMarkup
	require.NoError(t, json.Unmarshal([]byte(msg.Get("reply_markup")), &nav))
	require.Len(t, nav.InlineKeyboard, 1)
	require.Len(t, nav.InlineKeyboard[0], 1)
	refresh := *nav.InlineKeyboard[0][0].CallbackData
	require.LessOrEqual(t, len(refresh), 64)
	require.Equal(t, "assets:"+accountScope(s, 31)+":0", refresh)
	client.accounts[0].Balances[0].Amount.MinorUnits = 50000
	h.HandleUpdate(ctx, tapMenu(refresh))
	require.Len(t, api.messages, 3)
	require.Equal(t, "editMessageText", api.messages[2].Get("method"))
	require.Equal(t, "21", api.messages[2].Get("message_id"))
	require.Contains(t, api.messages[2].Get("text"), "500,00 EUR")
	client.accounts[0].Balances[0].Amount.MinorUnits = 0
	client.accounts[0].Balances[1].Amount.MinorUnits = 0
	h.HandleUpdate(ctx, tapMenu(refresh))
	require.Contains(t, api.messages[3].Get("text"), "Нет банковских счетов")
	require.NotContains(t, api.messages[3].Get("text"), "Card")
	require.Equal(t, []string{"family/token", "family/token", "family/token"}, client.calls)
	got, err := h.prefs.GetPreferences(ctx, 31)
	require.NoError(t, err)
	require.Equal(t, pref, got)
	state, err := h.states.GetState(ctx, 31)
	require.NoError(t, err)
	require.Equal(t, "pending", state.Context["op_id"])

	// Old messages must not expose another budget or member, even in the same chat.
	s.TenantID = "other"
	require.NoError(t, h.auth.sessionRepo.SaveSession(ctx, s))
	h.HandleUpdate(ctx, tapMenu(refresh))
	s.TenantID, s.UserID = "family", "different"
	require.NoError(t, h.auth.sessionRepo.SaveSession(ctx, s))
	h.HandleUpdate(ctx, tapMenu(refresh))
	require.Len(t, client.calls, 3)
	require.Len(t, api.messages, 4)
	require.Len(t, api.answers, 4)
	require.Contains(t, api.answers[3], "/assets")
}

func TestAssetsGuardAndErrors(t *testing.T) {
	h, api, s := newMenuHandler(t)
	ctx := t.Context()
	client := &balanceClient{err: errors.New("private backend details")}
	h.WithAccountClient(client)
	group := menuUpdate("/assets")
	group.Message.Chat = &tg.Chat{ID: -150, Type: "group"}
	h.HandleUpdate(ctx, group)
	require.Contains(t, api.messages[0].Get("text"), "личном чате")
	scope := accountScope(s, s.TelegramID)
	cb := tapMenu("assets:" + scope + ":0")
	cb.CallbackQuery.Message.Chat = group.Message.Chat
	h.HandleUpdate(ctx, cb)
	for _, suffix := range []string{"-1", "bad", "", "USD:0"} {
		h.HandleUpdate(ctx, tapMenu("assets:"+scope+":"+suffix))
	}
	require.Empty(t, client.calls)
	h.HandleUpdate(ctx, menuUpdate("/assets"))
	require.Len(t, client.calls, 1)
	require.Contains(t, api.messages[1].Get("text"), "Не удалось")
	require.NotContains(t, api.messages[1].Get("text"), "private backend details")
	require.NoError(t, h.auth.sessionRepo.DeleteSession(ctx, s.TelegramID))
	h.HandleUpdate(ctx, menuUpdate("/assets"))
	h.HandleUpdate(ctx, tapMenu("assets:"+scope+":0"))
	require.Contains(t, api.messages[2].Get("text"), "/login")
	require.Len(t, client.calls, 1)
}

func TestMenuNavigation(t *testing.T) {
	h, api, _ := newMenuHandler(t)
	h.WithAccountClient(&accountFixture{options: []*pb.TransactionAccountOption{{CurrencyCode: "EUR", Name: "Card", IsDefault: true}}})
	for _, tc := range []struct{ input, want string }{
		{"🧾 Операции", "пока нет операций"},
		{"📅 Платежи", "неоплаченных платежей нет"},
		{"📊 За месяц", "Доходы"},
		{"⚙️ Настройки", "Настройки"},
		{"/accounts", "Мои счета по умолчанию"},
		{"/help", "/menu"},
		{"/settings", "Настройки"},
	} {
		n := len(api.messages)
		h.HandleUpdate(t.Context(), menuUpdate(tc.input))
		require.Len(t, api.messages, n+1)
		require.Contains(t, api.messages[len(api.messages)-1].Get("text"), tc.want, tc.input)
	}
	for _, tc := range []struct{ button, want string }{
		{"menu:accounts", "EUR · Card"},
		{"menu:settings", "Сменить бюджет"},
		{"menu:categories", "Категории расходов"},
		{"help:categories", "/map"},
		{"help:", "Накопления"},
		{"help:payments", "/payments on 9"},
		{"help:assets", "/assets"},
		{"menu:language", "Русский"},
	} {
		h.HandleUpdate(t.Context(), tapMenu(tc.button))
		m := api.messages[len(api.messages)-1]
		require.Equal(t, "editMessageText", m.Get("method"))
		require.Contains(t, m.Get("text")+m.Get("reply_markup"), tc.want)
		require.NotContains(t, m.Get("reply_markup"), "v1:cat_select")
	}
	h.HandleUpdate(t.Context(), tapMenu("lang:en"))
	require.Contains(t, api.messages[len(api.messages)-1].Get("reply_markup"), "💰 Assets")
	h.HandleUpdate(t.Context(), menuUpdate("📊 This month"))
	require.Contains(t, api.messages[len(api.messages)-1].Get("text"), "Income")
	for _, locale := range []string{"", "ru", "en"} {
		cmd := ui.PrivateCommands(locale)
		require.Equal(t, "all_private_chats", cmd.Scope.Type)
		require.Equal(t, locale, cmd.LanguageCode)
		require.Equal(t, "assets", cmd.Commands[0].Command)
	}
}

type menuTransactions struct {
	grpcclient.FakeTransactionClient
	items []*pb.Transaction
}

func (f *menuTransactions) ListRecent(_ context.Context, _ string, limit int, _ string) ([]*pb.Transaction, error) {
	return f.items[:min(limit, len(f.items))], nil
}

func TestRecentMenuKeepsOriginalTransactionNumbers(t *testing.T) {
	h, api, s := newMenuHandler(t)
	client := &menuTransactions{}
	for i := 1; i <= 11; i++ {
		client.items = append(client.items, &pb.Transaction{
			Id: fmt.Sprintf("tx%d", i), UserId: s.UserID, TenantId: s.TenantID,
			Type:   pb.TransactionType_TRANSACTION_TYPE_EXPENSE,
			Amount: &pb.Money{CurrencyCode: "EUR", MinorUnits: 1250}, Comment: "обед",
		})
	}
	client.items[0].UserId = "other"
	client.items[1].RefundOf = "purchase"
	client.items[1].Amount.MinorUnits = -301
	h.WithTransactionClient(client)
	h.HandleUpdate(t.Context(), menuUpdate("🧾 Операции"))
	require.Len(t, api.messages, 1)
	require.Contains(t, api.messages[0].Get("text"), "2. +3,01 EUR  Возврат")
	require.Contains(t, api.messages[0].Get("text"), "3. −12,50 EUR")
	var kb tg.InlineKeyboardMarkup
	require.NoError(t, json.Unmarshal([]byte(api.messages[0].Get("reply_markup")), &kb))
	require.Len(t, kb.InlineKeyboard, 2)
	require.Equal(t, "✎ 3", kb.InlineKeyboard[0][0].Text)
	require.Equal(t, "edit:recent:tx3", *kb.InlineKeyboard[0][0].CallbackData)
	h.HandleUpdate(t.Context(), menuUpdate("/recent 11"))
	require.Len(t, api.messages, 3)
	require.Contains(t, api.messages[2].Get("text"), "11. −12,50 EUR")
	require.Contains(t, api.messages[2].Get("reply_markup"), "edit:recent:tx11")
}

func TestMenuSettingsApplyAndReturn(t *testing.T) {
	h, api, s := newMenuHandler(t)
	ctx := t.Context()
	h.HandleUpdate(ctx, menuUpdate("/stats"))
	require.Contains(t, api.messages[0].Get("reply_markup"), "💰 Накопления")
	h.HandleUpdate(ctx, tapMenu("cur:EUR"))
	require.Equal(t, "editMessageText", api.messages[1].Get("method"))
	require.Contains(t, api.messages[1].Get("reply_markup"), "Валюта ввода · EUR")
	h.HandleUpdate(ctx, tapMenu("lang:en"))
	h.HandleUpdate(ctx, tapMenu("cur:ZZZ"))
	pref, err := h.prefs.GetPreferences(ctx, s.TelegramID)
	require.NoError(t, err)
	require.Equal(t, "en", pref.Language)
	require.Equal(t, "EUR", pref.DefaultCurrency)
	h.HandleUpdate(ctx, tapMenu("tenant:tenant-2"))
	h.HandleUpdate(ctx, tapMenu("tenant:unavailable"))
	current, err := h.auth.GetSession(ctx, s.TelegramID)
	require.NoError(t, err)
	require.Equal(t, "tenant-2", current.TenantID)
	h.HandleUpdate(ctx, menuUpdate("/logout"))
	h.HandleUpdate(ctx, menuUpdate("/menu"))
	m := api.messages[len(api.messages)-1]
	require.Contains(t, m.Get("text"), "/login")
	require.Contains(t, m.Get("reply_markup"), "remove_keyboard")
}

func TestNewEnglishChatLogin(t *testing.T) {
	h, api, _ := newMenuHandler(t)
	h.auth.oauthClient = &fakeOAuthClient{}
	send := func(text string) string {
		u := menuUpdate(text)
		u.Message.From.ID, u.Message.Chat.ID = 42, 42
		u.Message.From.LanguageCode = "en-GB"
		h.HandleUpdate(t.Context(), u)
		return api.messages[len(api.messages)-1].Get("text")
	}
	h.auth.webBaseURL = "https://budget.example.test/"
	require.Contains(t, send("/start"), "Open Budget")
	first := linkFromLastMessage(t, api, "en")
	require.Contains(t, send("/login"), "Open Budget")
	key := linkFromLastMessage(t, api, "en")
	require.Equal(t, http.StatusGone, redeemTestLink(h, first).Code)
	require.Equal(t, http.StatusNoContent, redeemTestLink(h, key).Code)
	require.Contains(t, api.messages[len(api.messages)-1].Get("text"), "250 coffee")
	session, err := h.auth.GetSession(t.Context(), 42)
	require.NoError(t, err)
	require.Equal(t, "tenant_123", session.TenantID)
	require.Contains(t, send("/help"), "receipt photo")
	require.True(t, h.saveSetting(t.Context(), 42, "lang", "ru"))
	require.Contains(t, send("/start"), "Отправьте сумму")
}
