package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"budget-bot/internal/domain"
	grpcclient "budget-bot/internal/grpc"
	"budget-bot/internal/llm"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	"budget-bot/internal/testutil"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestPhotoCurrencyEvidence(t *testing.T) {
	for _, tc := range []struct {
		marks []string
		want  string
	}{
		{nil, ""}, {[]string{"$"}, ""}, {[]string{"¥"}, ""}, {[]string{"€"}, "EUR"},
		{[]string{"EUR", "€"}, "EUR"}, {[]string{"₽"}, "RUB"}, {[]string{"USD", "$"}, "USD"},
		{[]string{"CAD", "$"}, "CAD"}, {[]string{"RM"}, "MYR"}, {[]string{"EUR", "$"}, ""},
		{[]string{"EUR", "USD"}, ""}, {[]string{"XXX"}, ""},
	} {
		require.Equal(t, tc.want, printedCurrency(tc.marks))
	}
}

type receiptReaderFixture struct{ calls int }

func (f *receiptReaderFixture) ReadReceipt(_ context.Context, photo []byte, cats []string) (llm.Receipt, error) {
	if string(photo) != "uploaded image" || len(cats) != 2 {
		return llm.Receipt{}, errors.New("unexpected input")
	}
	f.calls++
	return llm.Receipt{IsReceipt: true, Date: "2026-11-29", Merchant: "Market", Total: "6.70", CurrencyMarks: []string{"$"}, Groups: []llm.ReceiptGroup{{Category: 1, Amount: "4.10"}, {Category: 2, Amount: "2.60"}}}, nil
}

type photoWrites struct {
	grpcclient.FakeTransactionClient
	calls      int
	creates    map[string]*pb.Transaction
	splitCalls int
	failSplit  bool
}

func (f *photoWrites) CreateTransaction(_ context.Context, r *grpcclient.CreateTransactionRequest, _ string) (*pb.Transaction, error) {
	f.calls++
	if tx := f.creates[r.RequestKey]; tx != nil {
		return tx, nil
	}
	tx := &pb.Transaction{Id: "one-debit", TenantId: r.TenantID, CategoryId: r.CategoryID, Amount: &pb.Money{MinorUnits: r.AmountMinor, CurrencyCode: r.Currency}}
	f.creates[r.RequestKey] = tx
	return tx, nil
}
func (f *photoWrites) SetSplit(_ context.Context, _, _ string, req *pb.SetTransactionSplitRequest) (*pb.Transaction, error) {
	if req.Id != "one-debit" || req.RequestKey == "" || len(req.CategoryParts) != 1 {
		return nil, errors.New("unexpected split")
	}
	f.splitCalls++
	if f.failSplit {
		f.failSplit = false
		return nil, errors.New("transient error")
	}
	return &pb.Transaction{Id: req.Id, CategoryParts: req.CategoryParts}, nil
}

func TestReceiptPhotoRequiresReviewedAmountCurrencyAndOwner(t *testing.T) {
	ctx := context.Background()
	db := testutil.OpenMigratedSQLite(t)
	sessions := repository.NewSQLiteSessionRepository(db)
	s := &repository.UserSession{TelegramID: 51, UserID: "owner", TenantID: "family", AccessToken: "test", AccessTokenExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, sessions.SaveSession(ctx, s))
	type message struct {
		id           int
		text, markup string
	}
	var sent []message
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			fmt.Fprint(w, `{"ok":true,"result":{"id":7,"is_bot":true}}`)
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			fmt.Fprint(w, `{"ok":true,"result":{"file_id":"photo","file_path":"photos/demo.jpg"}}`)
		case strings.Contains(r.URL.Path, "/file/bot"):
			fmt.Fprint(w, "uploaded image")
		case strings.HasSuffix(r.URL.Path, "/sendMessage"), strings.HasSuffix(r.URL.Path, "/editMessageText"):
			m := message{len(sent) + 10, r.FormValue("text"), r.FormValue("reply_markup")}
			sent = append(sent, m)
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, m.id)
		default:
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}
	}))
	defer ts.Close()
	api, err := tg.NewBotAPIWithAPIEndpoint("TEST", ts.URL+"/bot%s/%s")
	require.NoError(t, err)
	log := zap.NewNop()
	reader := &receiptReaderFixture{}
	writes := &photoWrites{creates: map[string]*pb.Transaction{}, failSplit: true}
	cats := &MockCategoryClient{categories: []*domain.Category{{ID: "food", Name: "Food"}, {ID: "home", Name: "Home"}}}
	h := NewHandler(api, repository.NewSQLiteDialogStateRepository(db), NewOAuthManager(nil, sessions, log, ""), nil, cats, log).WithTransactionClient(writes)
	h.WithPhotoReceipts(db, reader, ts.URL)
	chat := &tg.Chat{ID: s.TelegramID}
	user := &tg.User{ID: chat.ID}
	source := tg.Update{Message: &tg.Message{MessageID: 1, Date: 1795968000, Chat: chat, From: user, Photo: []tg.PhotoSize{{FileID: "photo", Width: 1280, Height: 960}}}}
	click := func(v int, action string) {
		h.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "tap", From: user, Message: &tg.Message{MessageID: 10, Chat: chat}, Data: fmt.Sprintf("rc:1:%d:%s", v, action)}})
	}
	correction := func(prompt message, text string) {
		h.HandleUpdate(ctx, tg.Update{Message: &tg.Message{MessageID: 44, Chat: chat, From: user, Text: text, ReplyToMessage: &tg.Message{MessageID: prompt.id, From: &api.Self, Text: prompt.text}}})
	}
	h.HandleUpdate(ctx, source)
	h.HandleUpdate(ctx, source)
	require.Equal(t, 1, reader.calls)
	require.Contains(t, sent[0].text, "6.70")
	require.NotContains(t, sent[0].markup, ":save")
	click(1, "save")
	require.Zero(t, writes.calls)
	click(1, "EUR")
	require.Contains(t, sent[len(sent)-1].markup, "6.70 EUR")
	click(2, "edit")
	prompt := sent[len(sent)-1]
	correction(prompt, "7.00 EUR 2026-11-28")
	require.Contains(t, sent[len(sent)-1].text, "7.00 EUR")
	require.Contains(t, sent[len(sent)-1].text, "2026-11-28")
	click(2, "save")
	require.Zero(t, writes.calls)
	click(3, "c0")
	click(4, "p1")
	correction(sent[len(sent)-1], "2.55")
	require.Contains(t, sent[len(sent)-1].text, "Food · 4.45 EUR")
	require.Contains(t, sent[len(sent)-1].text, "Home · 2.55 EUR")
	s.TenantID = "other"
	require.NoError(t, sessions.SaveSession(ctx, s))
	click(5, "save")
	require.Zero(t, writes.calls)
	s.TenantID = "family"
	require.NoError(t, sessions.SaveSession(ctx, s))
	click(5, "save")
	require.Equal(t, 1, writes.calls)
	require.Contains(t, sent[len(sent)-1].text, "Расход записан")
	click(5, "cancel")
	click(5, "save")
	click(5, "save")
	require.Equal(t, 1, writes.calls)
	require.Equal(t, 2, writes.splitCalls)
	c, err := h.photos.card(ctx, s, 1)
	require.NoError(t, err)
	require.Equal(t, "saved", c.status)
	require.Equal(t, "one-debit", c.txID)
	for _, tx := range writes.creates {
		require.EqualValues(t, 700, tx.GetAmount().GetMinorUnits())
		require.Equal(t, "EUR", tx.GetAmount().GetCurrencyCode())
	}
	source.Message.MessageID = 2
	h.HandleUpdate(ctx, source)
	h.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "tap", From: user, Message: &tg.Message{Chat: chat}, Data: "rc:2:1:cancel"}})
	c, err = h.photos.card(ctx, s, 2)
	require.NoError(t, err)
	require.Equal(t, "cancelled", c.status)
}

func TestPhotoMismatchRequiresNewCategoryAndValidTotal(t *testing.T) {
	cats := []*domain.Category{{ID: "food", Name: "Food"}}
	d := readPhotoDraft(llm.Receipt{Total: "12.34", CurrencyMarks: []string{"€"}, Groups: []llm.ReceiptGroup{{Category: 1, Amount: "11.00"}}}, cats, time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC))
	require.Empty(t, d.Groups)
	require.False(t, d.ready())
	require.True(t, d.FallbackDate)
	require.False(t, d.correct("12.30 $"))
	require.False(t, d.correct("12.30 EUR 2026-02-31"))
	require.False(t, d.correct("0 EUR"))
	require.False(t, d.correct("9999999999999999999999 USD"))
	require.True(t, d.correct("12,43 USD"))
	require.EqualValues(t, 1243, d.Amount)
}
