package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"budget-bot/internal/domain"
	grpcclient "budget-bot/internal/grpc"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	"budget-bot/internal/testutil"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type splitTransactionFixture struct {
	grpcclient.FakeTransactionClient
	tx              *pb.Transaction
	creates, writes int
}

func (f *splitTransactionFixture) CreateTransaction(_ context.Context, req *grpcclient.CreateTransactionRequest, _ string) (*pb.Transaction, error) {
	f.creates++
	f.tx = &pb.Transaction{Id: uuid.NewString(), UserId: "owner", TenantId: req.TenantID, Type: pb.TransactionType_TRANSACTION_TYPE_EXPENSE,
		Amount: &pb.Money{MinorUnits: req.AmountMinor, CurrencyCode: req.Currency}, CategoryId: req.CategoryID, Comment: req.Description}
	return f.tx, nil
}
func (f *splitTransactionFixture) GetTransaction(context.Context, string, string, string) (*pb.Transaction, error) {
	return f.tx, nil
}
func (f *splitTransactionFixture) SetSplit(_ context.Context, _, _ string, req *pb.SetTransactionSplitRequest) (*pb.Transaction, error) {
	if req.ExpectedVersion != f.tx.SplitVersion {
		return nil, fmt.Errorf("stale")
	}
	f.writes++
	f.tx.SplitVersion++
	f.tx.CategoryParts = req.CategoryParts
	return f.tx, nil
}

func TestTelegramSplitFromSavedReceipt(t *testing.T) {
	ctx := context.Background()
	db := testutil.OpenMigratedSQLite(t)
	sessions := repository.NewSQLiteSessionRepository(db)
	log := zap.NewNop()
	s := &repository.UserSession{TelegramID: 81, UserID: "owner", TenantID: "family", AccessToken: "test", AccessTokenExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, sessions.SaveSession(ctx, s))
	food, house := uuid.NewString(), uuid.NewString()
	categories := &MockCategoryClient{categories: []*domain.Category{{ID: food, Name: "Продукты"}, {ID: house, Name: "Бытовая химия"}}}
	mappings := repository.NewSQLiteCategoryMappingRepository(db)
	require.NoError(t, mappings.AddMapping(ctx, &repository.CategoryMapping{ID: uuid.NewString(), TenantID: s.TenantID, Keyword: "магазин", CategoryID: food}))
	type sent struct {
		id   int
		text string
		kb   tg.InlineKeyboardMarkup
	}
	calls := make(chan sent, 30)
	n := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(req.URL.Path, "/getMe"):
			fmt.Fprint(w, `{"ok":true,"result":{"id":7,"is_bot":true,"first_name":"test"}}`)
		case strings.HasSuffix(req.URL.Path, "/sendMessage"):
			n++
			m := sent{id: n, text: req.FormValue("text")}
			_ = json.Unmarshal([]byte(req.FormValue("reply_markup")), &m.kb)
			calls <- m
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, n)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	}))
	defer server.Close()
	api, err := tg.NewBotAPIWithAPIEndpoint("TEST", server.URL+"/bot%s/%s")
	require.NoError(t, err)
	fixture := &splitTransactionFixture{}
	h := NewHandler(api, repository.NewSQLiteDialogStateRepository(db), NewOAuthManager(nil, sessions, log, ""), mappings, categories, log).
		WithOperationContexts(repository.NewSQLiteOperationContextRepository(db)).WithPreferences(repository.NewSQLitePreferencesRepository(db)).WithTransactionClient(fixture)
	h.WithReceiptSplits(db)
	user := &tg.User{ID: 81}
	chat := &tg.Chat{ID: user.ID}
	next := func() sent {
		t.Helper()
		select {
		case m := <-calls:
			return m
		case <-time.After(time.Second):
			t.Fatal("missing Telegram message")
			return sent{}
		}
	}
	button := func(m sent, label string) string {
		t.Helper()
		for _, row := range m.kb.InlineKeyboard {
			for _, b := range row {
				if b.Text == label {
					return *b.CallbackData
				}
			}
		}
		t.Fatalf("missing %q", label)
		return ""
	}
	click := func(id int, data string) {
		t.Helper()
		require.LessOrEqual(t, len(data), 64)
		h.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "cb", From: user, Message: &tg.Message{Chat: chat, MessageID: id}, Data: data}})
	}
	h.HandleUpdate(ctx, tg.Update{Message: &tg.Message{From: user, Chat: chat, MessageID: 81, Text: "64 евро магазин", Date: int(time.Now().Unix())}})
	receipt := next()
	click(receipt.id, button(receipt, "Разделить"))
	menu := next()
	click(menu.id, button(menu, "Бытовая химия"))
	prompt := next()
	answer := func(input string) {
		h.HandleUpdate(ctx, tg.Update{Message: &tg.Message{From: user, Chat: chat, Text: input, ReplyToMessage: &tg.Message{MessageID: prompt.id}}})
	}
	answer("0")
	require.Contains(t, next().text, "Проверьте сумму")
	answer("64")
	require.Contains(t, next().text, "Проверьте сумму")
	require.Zero(t, fixture.writes)
	answer("15")
	preview := next()
	require.Contains(t, preview.text, "Продукты · 49.00 EUR")
	require.Contains(t, preview.text, "Бытовая химия · 15.00 EUR")
	save := button(preview, "Сохранить")
	require.Zero(t, fixture.writes)
	s.TenantID = "other"
	require.NoError(t, sessions.SaveSession(ctx, s))
	click(preview.id, save)
	require.Zero(t, fixture.writes)
	s.TenantID = "family"
	require.NoError(t, sessions.SaveSession(ctx, s))
	click(preview.id, save)
	click(preview.id, save)
	require.Equal(t, 1, fixture.creates)
	require.Equal(t, 1, fixture.writes)
	require.EqualValues(t, 6400, fixture.tx.Amount.MinorUnits)
	require.Equal(t, food, fixture.tx.CategoryId)
	require.Equal(t, house, fixture.tx.CategoryParts[0].CategoryId)
}
