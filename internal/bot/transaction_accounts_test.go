package bot

import (
	"budget-bot/internal/bot/ui"
	grpcclient "budget-bot/internal/grpc"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	"budget-bot/internal/testutil"
	"context"
	"fmt"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"testing"
	"time"
)

type accountFixture struct {
	grpcclient.FakeTransactionClient
	options []*pb.TransactionAccountOption
	saved   map[string]*pb.Transaction
}

func (f *accountFixture) ListAssetAccounts(context.Context, string, string) ([]*pb.AssetAccount, error) {
	panic("unexpected balance request")
}

func (f *accountFixture) List(context.Context, string, string) ([]*pb.TransactionAccountOption, error) {
	return f.options, nil
}
func (f *accountFixture) SetDefault(_ context.Context, _, _, currency, id string) error {
	for _, a := range f.options {
		if a.CurrencyCode == currency {
			a.IsDefault = a.AccountId == id
		}
	}
	return nil
}
func (f *accountFixture) CreateTransaction(_ context.Context, req *grpcclient.CreateTransactionRequest, _ string) (*pb.Transaction, error) {
	tx := &pb.Transaction{Id: uuid.NewString(), UserId: "member", TenantId: req.TenantID, Amount: &pb.Money{MinorUnits: req.AmountMinor, CurrencyCode: req.Currency}, Comment: req.Description, CategoryId: req.CategoryID}
	for _, a := range f.options {
		if a.IsDefault && a.CurrencyCode == req.Currency {
			tx.AssetAccountId, tx.AssetAccountName = a.AccountId, a.Name
		}
	}
	f.saved[tx.Id] = tx
	return tx, nil
}
func (f *accountFixture) GetTransaction(_ context.Context, _, id, _ string) (*pb.Transaction, error) {
	return f.saved[id], nil
}
func (f *accountFixture) UpdateTransactionAccount(_ context.Context, _, id, account, _ string) (*pb.Transaction, error) {
	tx := f.saved[id]
	tx.AssetAccountId, tx.AssetAccountName = account, ""
	for _, a := range f.options {
		if a.AccountId == account {
			tx.AssetAccountName = a.Name
		}
	}
	return tx, nil
}

func TestTelegramAccountsFromSettingsToReceipt(t *testing.T) {
	ctx := context.Background()
	db := testutil.OpenMigratedSQLite(t)
	sessions := repository.NewSQLiteSessionRepository(db)
	session := &repository.UserSession{TelegramID: 81, UserID: "member", TenantID: "budget", AccessToken: "token", RefreshToken: "refresh", AccessTokenExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, sessions.SaveSession(ctx, session))
	log := zap.NewNop()
	ops := repository.NewSQLiteOperationContextRepository(db)
	mappings := repository.NewSQLiteCategoryMappingRepository(db)
	require.NoError(t, mappings.AddMapping(ctx, &repository.CategoryMapping{ID: uuid.NewString(), TenantID: "budget", Keyword: "кофе", CategoryID: "cat-food"}))
	states := repository.NewSQLiteDialogStateRepository(db)
	bank, cash := uuid.NewString(), uuid.NewString()
	fixture := &accountFixture{saved: map[string]*pb.Transaction{}, options: []*pb.TransactionAccountOption{
		{AccountId: bank, Name: "Santander", CurrencyCode: "EUR"}, {AccountId: cash, Name: "Wallet", CurrencyCode: "EUR"}, {AccountId: uuid.NewString(), Name: "Bakai", CurrencyCode: "USD"},
	}}
	h := NewHandler(testutil.NewTestBot(t), states, NewOAuthManager(nil, sessions, log, ""), mappings, nil, log).
		WithPreferences(repository.NewSQLitePreferencesRepository(db)).WithOperationContexts(ops).WithAccountClient(fixture).WithTransactionClient(fixture)
	message := &tg.Message{From: &tg.User{ID: 81}, Chat: &tg.Chat{ID: 81}, MessageID: 7, Date: int(time.Now().Unix()), Text: "/accounts"}
	h.HandleUpdate(ctx, tg.Update{Message: message})
	click := func(data string) {
		require.LessOrEqual(t, len(data), 64)
		h.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{From: message.From, Message: message, Data: data, ID: "callback"}})
	}
	scope := accountScope(session, 81)
	click("acct:currency:" + scope + ":EUR")
	click("acct:set:" + scope + ":EUR:" + ui.ShortID(bank))
	require.True(t, fixture.options[0].IsDefault)
	message.Entities = nil
	message.Text = "20 евро кофе"
	message.MessageID++
	h.HandleUpdate(ctx, tg.Update{Message: message})
	var op, id string
	require.NoError(t, db.QueryRow("SELECT op_id,transaction_id FROM operation_contexts WHERE telegram_id=81").Scan(&op, &id))
	require.Equal(t, "\nСчёт: Santander", accountLine("ru", fixture.saved[id]))

	// A second draft with manual category selection must not steal the first receipt's account picker.
	click("acct:edit:" + op)
	message.Text = "6 евро билеты"
	message.MessageID++
	h.HandleUpdate(ctx, tg.Update{Message: message})
	draft, err := states.GetState(ctx, 81)
	require.NoError(t, err)
	click(fmt.Sprintf("v1:cat_select:cat-food:%s", draft.Context["op_id"]))
	click("acct:pick:" + ui.ShortID(op) + ":" + ui.ShortID(cash))
	require.Len(t, fixture.saved, 2)
	require.Equal(t, cash, fixture.saved[id].AssetAccountId)
	for txID, tx := range fixture.saved {
		if txID != id {
			require.Equal(t, bank, tx.AssetAccountId)
		}
	}
	click("acct:pick:" + ui.ShortID(op) + ":-")
	require.Empty(t, fixture.saved[id].AssetAccountId)
	require.True(t, fixture.options[0].IsDefault)
	session.TenantID = "another"
	require.NoError(t, sessions.SaveSession(ctx, session))
	click("acct:pick:" + ui.ShortID(op) + ":" + ui.ShortID(cash))
	click("acct:set:" + scope + ":EUR:-")
	require.Empty(t, fixture.saved[id].AssetAccountId)
	require.True(t, fixture.options[0].IsDefault)
}

func TestOnlyShowEligibleReceiptAccounts(t *testing.T) {
	fixture := &accountFixture{}
	h := &Handler{accounts: fixture}
	tx := &pb.Transaction{Amount: &pb.Money{CurrencyCode: "EUR"}}
	keyboard := func(expense bool) *tg.Message {
		kb := ui.CreatePostSelectionKeyboard("manual", "test", "en", expense, h.canChangeAccount(t.Context(), &repository.UserSession{}, tx))
		return &tg.Message{ReplyMarkup: &kb}
	}
	require.Empty(t, accountLine("en", tx))
	require.False(t, hasAccountAction(keyboard(true)))
	require.Len(t, keyboard(false).ReplyMarkup.InlineKeyboard, 2)
	require.Equal(t, "Split", keyboard(true).ReplyMarkup.InlineKeyboard[1][0].Text)
	fixture.options = []*pb.TransactionAccountOption{{AccountId: "bank", CurrencyCode: "RUB"}}
	require.False(t, hasAccountAction(keyboard(true)))
	fixture.options[0].CurrencyCode = "EUR"
	require.True(t, hasAccountAction(keyboard(true)))
}
