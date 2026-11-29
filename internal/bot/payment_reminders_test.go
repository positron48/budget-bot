package bot

import (
	"context"
	"fmt"
	"testing"
	"time"

	"budget-bot/internal/bot/ui"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	"budget-bot/internal/testutil"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type paymentFixture struct {
	pb.RecurringPaymentServiceClient
	o         *pb.PaymentOccurrence
	confirmed []*pb.ConfirmPaymentRequest
}

func (f *paymentFixture) ListPaymentOccurrences(ctx context.Context, _ *pb.ListPaymentOccurrencesRequest, _ ...grpc.CallOption) (*pb.ListPaymentOccurrencesResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	if len(md.Get("authorization")) != 1 || len(md.Get("x-tenant-id")) != 1 {
		return nil, fmt.Errorf("missing session scope")
	}
	return &pb.ListPaymentOccurrencesResponse{Occurrences: []*pb.PaymentOccurrence{f.o}, Total: 1}, nil
}
func (f *paymentFixture) GetPaymentOccurrence(context.Context, *pb.GetPaymentOccurrenceRequest, ...grpc.CallOption) (*pb.GetPaymentOccurrenceResponse, error) {
	return &pb.GetPaymentOccurrenceResponse{Occurrence: f.o}, nil
}
func (f *paymentFixture) ConfirmPayment(_ context.Context, r *pb.ConfirmPaymentRequest, _ ...grpc.CallOption) (*pb.ConfirmPaymentResponse, error) {
	f.confirmed = append(f.confirmed, r)
	f.o.Status = "paid"
	f.o.Version++
	return &pb.ConfirmPaymentResponse{Occurrence: f.o}, nil
}

func TestPaymentDueLocalDay(t *testing.T) {
	o := &pb.PaymentOccurrence{Status: "planned", Timezone: "Europe/Madrid", DueDate: "2026-03-29"}
	for _, tc := range []struct {
		instant string
		want    bool
	}{
		{"2026-03-28T09:00:00Z", false}, {"2026-03-29T06:59:59Z", false}, {"2026-03-29T07:00:00Z", true},
		{"2026-03-29T21:59:59Z", true}, {"2026-03-29T22:00:00Z", false},
	} {
		now, err := time.Parse(time.RFC3339, tc.instant)
		require.NoError(t, err)
		require.Equal(t, tc.want, paymentDue(o, now, 9), tc.instant)
	}
	o.Status = "paid"
	require.False(t, paymentDue(o, time.Date(2026, 3, 29, 12, 0, 0, 0, time.UTC), 9))
}

func TestReminderDeliveryAndConfirmation(t *testing.T) {
	ctx := context.Background()
	db := testutil.OpenMigratedSQLite(t)
	sessions := repository.NewSQLiteSessionRepository(db)
	s := &repository.UserSession{TelegramID: 81, UserID: "member", TenantID: "budget", AccessToken: "token", RefreshToken: "refresh", AccessTokenExpiresAt: time.Now().Add(time.Hour), RefreshTokenExpiresAt: time.Now().Add(24 * time.Hour)}
	require.NoError(t, sessions.SaveSession(ctx, s))
	h := NewHandler(testutil.NewTestBot(t), repository.NewSQLiteDialogStateRepository(db), NewOAuthManager(nil, sessions, zap.NewNop(), ""), nil, nil, zap.NewNop())
	now := time.Now().UTC()
	o := &pb.PaymentOccurrence{Id: uuid.NewString(), Name: "Rent", Status: "planned", Version: 1, DueDate: now.Format(time.DateOnly), Timezone: "UTC", CurrencyCode: "EUR"}
	api := &paymentFixture{o: o}
	h.WithPayments(api, db)
	msg := &tg.Message{From: &tg.User{ID: 81}, Chat: &tg.Chat{ID: 81}, Text: "/payments on 0"}
	h.HandleUpdate(ctx, tg.Update{Message: msg})
	require.NoError(t, h.dispatchReminders(ctx))
	require.NoError(t, h.dispatchReminders(ctx))
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM payment_deliveries").Scan(&count))
	require.Equal(t, 1, count)
	var card int64
	require.NoError(t, db.QueryRow("SELECT id FROM payment_cards WHERE telegram_id=81").Scan(&card))
	click := &tg.CallbackQuery{Message: msg, From: msg.From, ID: "cb", Data: fmt.Sprintf("pay:%d:new", card)}
	h.HandleUpdate(ctx, tg.Update{CallbackQuery: click})
	require.Empty(t, api.confirmed)
	var prompt int
	require.NoError(t, db.QueryRow("SELECT message_id FROM payment_prompts WHERE card_id=?", card).Scan(&prompt))
	msg.Text = "23,45"
	msg.Entities = nil
	msg.ReplyToMessage = &tg.Message{MessageID: prompt}
	h.HandleUpdate(ctx, tg.Update{Message: msg})
	h.HandleUpdate(ctx, tg.Update{Message: msg})
	require.Len(t, api.confirmed, 1)
	require.EqualValues(t, 2345, api.confirmed[0].GetNewExpense().Amount)
	o.Id = uuid.NewString()
	o.Version = 1
	o.Status = "planned"
	amount := int64(4000)
	o.ExactAmount = &amount
	require.NoError(t, h.dispatchReminders(ctx))
	require.NoError(t, db.QueryRow("SELECT id FROM payment_cards WHERE occurrence_id=?", o.Id).Scan(&card))
	click.Data = fmt.Sprintf("pay:%d:new", card)
	s.TenantID = "other"
	require.NoError(t, sessions.SaveSession(ctx, s))
	h.HandleUpdate(ctx, tg.Update{CallbackQuery: click})
	require.Len(t, api.confirmed, 1)
	s.TenantID = "budget"
	require.NoError(t, sessions.SaveSession(ctx, s))
	h.HandleUpdate(ctx, tg.Update{CallbackQuery: click})
	h.HandleUpdate(ctx, tg.Update{CallbackQuery: click})
	require.Len(t, api.confirmed, 2)
	require.Equal(t, amount, api.confirmed[1].GetNewExpense().Amount)
	o.Id = uuid.NewString()
	o.Version = 1
	o.Status = "planned"
	tx := &pb.Transaction{Id: uuid.NewString(), TenantId: s.TenantID, Type: pb.TransactionType_TRANSACTION_TYPE_EXPENSE, Amount: &pb.Money{MinorUnits: amount, CurrencyCode: "EUR"}, OccurredAt: timestamppb.New(now.Add(-time.Hour))}
	h.WithTransactionClient(&accountFixture{saved: map[string]*pb.Transaction{tx.Id: tx}})
	require.NoError(t, h.dispatchReminders(ctx))
	require.NoError(t, db.QueryRow("SELECT id FROM payment_cards WHERE occurrence_id=?", o.Id).Scan(&card))
	click.Data = fmt.Sprintf("pay:%d:link:%s:%s", card, ui.ShortID(tx.Id), expenseSignature(tx))
	require.LessOrEqual(t, len(click.Data), 64)
	h.HandleUpdate(ctx, tg.Update{CallbackQuery: click})
	require.Len(t, api.confirmed, 3)
	require.Equal(t, tx.Id, api.confirmed[2].GetExistingTransaction().TransactionId)
	require.Nil(t, api.confirmed[2].GetNewExpense())
}
