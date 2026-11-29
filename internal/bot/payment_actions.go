package bot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"budget-bot/internal/bot/ui"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type paymentHandler struct {
	api pb.RecurringPaymentServiceClient
	db  *sql.DB
}

func (h *Handler) WithPayments(api pb.RecurringPaymentServiceClient, db *sql.DB) {
	if api != nil && db != nil {
		h.payments = &paymentHandler{api: api, db: db}
	}
}

func paymentContext(ctx context.Context, s *repository.UserSession) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+s.AccessToken, "x-tenant-id", s.TenantID)
}

func displayPaymentAmount(minor int64, currency string) string {
	return fmt.Sprintf("%d.%02d %s", minor/100, minor%100, currency)
}

var paymentDecimal = regexp.MustCompile(`^[0-9]+([,.][0-9]{1,2})?$`)

func parsePaymentAmount(input string) (int64, error) {
	s := strings.TrimSpace(input)
	if !paymentDecimal.MatchString(s) {
		return 0, fmt.Errorf("invalid amount")
	}
	whole, fraction, _ := strings.Cut(strings.ReplaceAll(s, ",", "."), ".")
	minor, err := strconv.ParseInt(whole+(fraction + "00")[:2], 10, 64)
	if err != nil || minor <= 0 {
		return 0, fmt.Errorf("invalid amount")
	}
	return minor, nil
}

func paymentCard(locale string, id int64, o *pb.PaymentOccurrence) (string, tg.InlineKeyboardMarkup) {
	text := tr(locale, "Сегодня к оплате · ", "Due today · ") + o.Name
	if o.ExactAmount != nil {
		text += "\n" + displayPaymentAmount(*o.ExactAmount, o.CurrencyCode)
	} else if o.ExpectedAmount != nil {
		text += "\n" + tr(locale, "Ориентир: ", "Estimate: ") + displayPaymentAmount(*o.ExpectedAmount, o.CurrencyCode)
	}
	prefix := fmt.Sprintf("pay:%d:", id)
	label := tr(locale, "Оплачено", "Mark paid")
	if o.ExactAmount == nil {
		label = tr(locale, "Ввести сумму", "Enter amount")
	}
	return text, tg.NewInlineKeyboardMarkup(
		tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(label, prefix+"new")),
		tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Привязать расход", "Link expense"), prefix+"list")),
	)
}

// A stored card binds every action to the recipient, budget and version that were displayed.
func (h *Handler) currentPayment(ctx context.Context, s *repository.UserSession, chat, id int64) (*pb.PaymentOccurrence, error) {
	var occurrence string
	var version int64
	err := h.payments.db.QueryRowContext(ctx, `SELECT occurrence_id,version FROM payment_cards
		WHERE id=? AND telegram_id=? AND user_id=? AND tenant_id=?`, id, chat, s.UserID, s.TenantID).Scan(&occurrence, &version)
	if err != nil {
		return nil, err
	}
	response, err := h.payments.api.GetPaymentOccurrence(paymentContext(ctx, s), &pb.GetPaymentOccurrenceRequest{Id: occurrence, TargetCurrencyCode: "EUR"})
	if err != nil {
		return nil, err
	}
	o := response.GetOccurrence()
	if o == nil || o.Version != version || (o.Status != "planned" && o.Status != "overdue") {
		return nil, fmt.Errorf("payment changed")
	}
	return o, nil
}

func expenseSignature(t *pb.Transaction) string {
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s/%s", t.Id, t.GetAmount().GetMinorUnits(), t.GetAmount().GetCurrencyCode(), t.GetOccurredAt().AsTime().Format(time.RFC3339Nano))))
	return base64.RawURLEncoding.EncodeToString(hash[:6])
}

func eligibleExpense(t *pb.Transaction, o *pb.PaymentOccurrence) bool {
	return t.GetType() == pb.TransactionType_TRANSACTION_TYPE_EXPENSE && t.GetAmount().GetCurrencyCode() == o.CurrencyCode && t.GetAmount().GetMinorUnits() > 0 && t.PaymentOccurrenceId == "" && t.OccurredAt != nil && !t.OccurredAt.AsTime().After(time.Now()) && (o.ExactAmount == nil || *o.ExactAmount == t.Amount.MinorUnits)
}

func (h *Handler) confirmPayment(ctx context.Context, s *repository.UserSession, o *pb.PaymentOccurrence, amount int64, existing *pb.Transaction) error {
	req := &pb.ConfirmPaymentRequest{OccurrenceId: o.Id, ExpectedVersion: o.Version, RequestKey: uuid.NewString()}
	if existing != nil {
		req.Expense = &pb.ConfirmPaymentRequest_ExistingTransaction{ExistingTransaction: &pb.PaymentExistingTransaction{TransactionId: existing.Id, ExpectedAmount: existing.Amount.MinorUnits, ExpectedCurrencyCode: o.CurrencyCode, ExpectedOccurredAt: existing.OccurredAt}}
	} else {
		req.Expense = &pb.ConfirmPaymentRequest_NewExpense{NewExpense: &pb.PaymentNewExpense{Amount: amount, CurrencyCode: o.CurrencyCode, OccurredAt: timestamppb.Now(), CategoryId: o.CategoryId, AccountId: o.AccountId, Comment: o.Name}}
	}
	_, err := h.payments.api.ConfirmPayment(paymentContext(ctx, s), req)
	return err
}

func (h *Handler) handlePaymentCallback(ctx context.Context, cb *tg.CallbackQuery) {
	if cb.From == nil || cb.Message == nil || cb.Message.Chat == nil || cb.Message.Chat.ID != cb.From.ID || h.payments == nil {
		return
	}
	chat := cb.From.ID
	locale := h.userLocale(ctx, chat)
	answer := tr(locale, "Данные изменились или платёж недоступен. Откройте /payments.", "Payment changed or unavailable. Open /payments.")
	defer func() { _, _ = h.bot.Request(tg.NewCallback(cb.ID, answer)) }()
	parts := strings.Split(cb.Data, ":")
	if len(parts) < 3 {
		return
	}
	s, err := h.auth.GetSession(ctx, chat)
	if err != nil || s == nil {
		return
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return
	}
	o, err := h.currentPayment(ctx, s, chat, id)
	if err != nil {
		return
	}
	switch parts[2] {
	case "new":
		if o.ExactAmount == nil {
			prompt := tg.NewMessage(chat, tr(locale, "Ответьте суммой платежа · ", "Reply with the amount for · ")+o.Name+" ("+o.CurrencyCode+")")
			prompt.ReplyMarkup = tg.ForceReply{ForceReply: true, Selective: true}
			msg, e := h.bot.Send(prompt)
			if e != nil {
				return
			}
			if _, e = h.payments.db.ExecContext(ctx, `INSERT INTO payment_prompts(telegram_id,message_id,card_id) VALUES(?,?,?)`, chat, msg.MessageID, id); e != nil {
				return
			}
			answer = ""
			return
		}
		err = h.confirmPayment(ctx, s, o, *o.ExactAmount, nil)
	case "list":
		items, e := h.txClient.ListRecent(ctx, s.TenantID, 50, s.AccessToken)
		if e != nil {
			return
		}
		var rows [][]tg.InlineKeyboardButton
		loc, e := time.LoadLocation(o.Timezone)
		if e != nil {
			return
		}
		for _, t := range items {
			if t.GetTenantId() != s.TenantID || !eligibleExpense(t, o) {
				continue
			}
			label := t.OccurredAt.AsTime().In(loc).Format("02.01") + " · " + displayPaymentAmount(t.Amount.MinorUnits, o.CurrencyCode) + " · " + t.Comment
			rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(label, fmt.Sprintf("pay:%d:link:%s:%s", id, ui.ShortID(t.Id), expenseSignature(t)))))
		}
		if len(rows) == 0 {
			answer = tr(locale, "Среди последних 50 операций нет подходящих расходов.", "No matching expenses among the last 50 transactions.")
			return
		}
		msg := tg.NewMessage(chat, tr(locale, "Выберите расход для платежа · ", "Choose the expense for · ")+o.Name)
		msg.ReplyMarkup = tg.NewInlineKeyboardMarkup(rows...)
		_, err = h.bot.Send(msg)
		if err == nil {
			answer = ""
		}
		return
	case "link":
		if len(parts) != 5 {
			return
		}
		txID, ok := ui.ExpandID(parts[3])
		if !ok {
			return
		}
		t, e := h.txClient.GetTransaction(ctx, s.TenantID, txID, s.AccessToken)
		if e != nil || t.GetTenantId() != s.TenantID || !eligibleExpense(t, o) || expenseSignature(t) != parts[4] {
			return
		}
		err = h.confirmPayment(ctx, s, o, t.Amount.MinorUnits, t)
	default:
		return
	}
	if err == nil {
		answer = tr(locale, "Оплата сохранена", "Payment recorded")
		_, _ = h.bot.Request(tg.NewEditMessageText(chat, cb.Message.MessageID, "✓ "+o.Name+" · "+answer))
	}
}

func (h *Handler) handlePaymentAmount(ctx context.Context, msg *tg.Message) bool {
	if h.payments == nil || msg.Chat == nil || msg.From == nil || msg.Chat.ID != msg.From.ID || msg.ReplyToMessage == nil {
		return false
	}
	chat := msg.From.ID
	locale := h.userLocale(ctx, chat)
	reply := func(text string) { _, _ = h.bot.Send(tg.NewMessage(chat, text)) }
	var id int64
	err := h.payments.db.QueryRowContext(ctx, `SELECT card_id FROM payment_prompts WHERE telegram_id=? AND message_id=?`, chat, msg.ReplyToMessage.MessageID).Scan(&id)
	if err != nil {
		prompt := msg.ReplyToMessage
		if prompt.From != nil && prompt.From.ID == h.bot.Self.ID && (strings.HasPrefix(prompt.Text, "Ответьте суммой платежа") || strings.HasPrefix(prompt.Text, "Reply with the amount for")) {
			reply(tr(locale, "Откройте платёж в /payments.", "Open the payment in /payments."))
			return true
		}
		return false
	}
	amount, e := parsePaymentAmount(msg.Text)
	if e != nil {
		reply(tr(locale, "Ответьте на запрос суммой, например 49,90.", "Reply to the prompt with an amount such as 49.90."))
		return true
	}
	s, e := h.auth.GetSession(ctx, chat)
	if e == nil && s != nil {
		o, err := h.currentPayment(ctx, s, chat, id)
		if err == nil && o.ExactAmount == nil && h.confirmPayment(ctx, s, o, amount, nil) == nil {
			reply("✓ " + o.Name + " · " + displayPaymentAmount(amount, o.CurrencyCode))
			return true
		}
	}
	reply(tr(locale, "Не удалось подтвердить оплату. Проверьте платёж в /payments.", "Could not confirm. Check /payments."))
	return true
}
