package bot

import (
	"context"
	"testing"
	"time"

	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	"budget-bot/internal/testutil"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseEditedMoney(t *testing.T) {
	for input, want := range map[string]string{"6,02": "EUR", "$6.02": "USD", "USD 6.02": "USD", "6.02$": "USD", "6,02 USD": "USD", "6.02 долларов": "USD", "6,02 CAD": "CAD", "6,02 ₽": "RUB"} {
		minor, currency, err := parseEditedMoney(input, "EUR")
		require.NoError(t, err, input)
		require.EqualValues(t, 602, minor)
		require.Equal(t, want, currency)
	}
	for _, input := range []string{"0", "-1 EUR", "5 €/$", "6 typo$", "6.02 USD 2026-11-20", "999999999999999999999.22", "6.022 EUR", "€6.02 $", "-6,02", "6,02-"} {
		_, _, err := parseEditedMoney(input, "EUR")
		require.Error(t, err, input)
	}
}

type editWrites struct {
	accountFixture
	patches      []*pb.UpdateTransactionRequest
	loseResponse bool
}

func (f *editWrites) UpdateTransactionAmount(_ context.Context, _, _ string, req *pb.UpdateTransactionRequest) (*pb.Transaction, error) {
	tx := f.saved[req.Id]
	if req.ExpectedSplitVersion == nil || req.ExpectedAssetAccountId == nil || *req.ExpectedSplitVersion != tx.SplitVersion || *req.ExpectedAssetAccountId != tx.AssetAccountId {
		return nil, status.Error(codes.Aborted, "stale")
	}
	f.patches = append(f.patches, req)
	tx.Amount, tx.AssetAccountId = req.Transaction.Amount, req.Transaction.AssetAccountId
	tx.SplitVersion++
	if f.loseResponse {
		f.loseResponse = false
		return nil, status.Error(codes.Unavailable, "response lost")
	}
	return tx, nil
}

func TestSavedAmountEditInTelegram(t *testing.T) {
	for _, tc := range []struct {
		name, input, account, currency string
		cancel, stale, lost            bool
	}{
		{name: "preserve selected account on amount-only income", input: "6,02", currency: "EUR", account: "manual"},
		{name: "move expense to USD default and recover lost reply", input: "6,02 $", currency: "USD", account: "usd", lost: true},
		{name: "unassigned if currency has no default", input: "6.02 GBP", currency: "GBP"},
		{name: "cancel confirmed preview", input: "6.02 $", currency: "USD", account: "usd", cancel: true},
		{name: "account changed in web", input: "6.02 $", currency: "USD", account: "usd", stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testutil.OpenMigratedSQLite(t)
			log := zap.NewNop()
			sessions := repository.NewSQLiteSessionRepository(db)
			s := &repository.UserSession{TelegramID: 81, UserID: "owner", TenantID: "family", AccessToken: "token", AccessTokenExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, sessions.SaveSession(ctx, s))
			tx := &pb.Transaction{Id: "purchase", TenantId: s.TenantID, UserId: s.UserID, Type: pb.TransactionType_TRANSACTION_TYPE_EXPENSE, SplitVersion: 3, AssetAccountId: "manual", Amount: &pb.Money{MinorUnits: 1200, CurrencyCode: "EUR"}, Comment: "магазин"}
			if tc.currency == "EUR" {
				tx.Type = pb.TransactionType_TRANSACTION_TYPE_INCOME
			}
			writes := &editWrites{accountFixture: accountFixture{saved: map[string]*pb.Transaction{tx.Id: tx}, options: []*pb.TransactionAccountOption{{CurrencyCode: "USD", AccountId: "usd", Name: "USD card", IsDefault: true}}}, loseResponse: tc.lost}
			api := testutil.NewTestBot(t)
			ops := repository.NewSQLiteOperationContextRepository(db)
			require.NoError(t, ops.Create(ctx, &repository.OperationContext{OpID: "op", TelegramID: s.TelegramID, TenantID: s.TenantID, TransactionID: &tx.Id, TxType: "expense"}))
			h := NewHandler(api, repository.NewSQLiteDialogStateRepository(db), NewOAuthManager(nil, sessions, log, ""), nil, nil, log).WithOperationContexts(ops).WithTransactionClient(writes).WithAccountClient(writes)
			h.WithReceiptDB(db)
			chat := &tg.Chat{ID: s.TelegramID}
			user := &tg.User{ID: s.TelegramID}
			click := func(data string) {
				h.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "test", Data: data, From: user, Message: &tg.Message{Chat: chat, MessageID: 22}}})
			}
			click("edit:op:op")
			input := &tg.Message{MessageID: 12, Text: tc.input, From: user, Chat: chat, ReplyToMessage: &tg.Message{MessageID: 1, From: &api.Self, Text: editPromptRU + "магазин"}}
			h.HandleUpdate(ctx, tg.Update{Message: input})
			e, err := h.loadAmountEdit(ctx, chat.ID, s, 1)
			require.NoError(t, err)
			require.Equal(t, tc.account, e.account)
			require.Equal(t, tc.currency, e.currency)
			require.EqualValues(t, 602, e.minor)
			require.Empty(t, writes.patches)
			// Switching budgets invalidates old Telegram buttons, even on the same account.
			s.TenantID = "other"
			require.NoError(t, sessions.SaveSession(ctx, s))
			click("edit:save:1:12")
			require.Empty(t, writes.patches)
			s.TenantID = "family"
			require.NoError(t, sessions.SaveSession(ctx, s))
			if tc.cancel {
				click("edit:cancel:1:12")
			}
			if tc.stale {
				tx.AssetAccountId = "changed"
			}
			click("edit:save:1:12")
			click("edit:save:1:12")
			if tc.cancel || tc.stale {
				require.Empty(t, writes.patches)
				require.EqualValues(t, 1200, tx.Amount.MinorUnits)
				return
			}
			require.Len(t, writes.patches, 1)
			require.Equal(t, []string{"amount", "asset_account_id"}, writes.patches[0].UpdateMask.Paths)
			require.Equal(t, tc.account, tx.AssetAccountId)
			require.Equal(t, tc.currency, tx.Amount.CurrencyCode)
			require.EqualValues(t, 602, tx.Amount.MinorUnits)
			require.Len(t, writes.saved, 1)
			_, err = h.loadAmountEdit(ctx, chat.ID, s, 1)
			require.Error(t, err)
		})
	}
}
