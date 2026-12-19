package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.uber.org/zap"
)

// Cover every local calendar date around UTC, then match the timezone of each payment.
func (h *Handler) todayPayments(ctx context.Context, s *repository.UserSession, now time.Time, earliestHour int) ([]*pb.PaymentOccurrence, error) {
	utc := now.UTC()
	req := &pb.ListPaymentOccurrencesRequest{FromDate: utc.AddDate(0, 0, -1).Format(time.DateOnly), ToDate: utc.AddDate(0, 0, 2).Format(time.DateOnly), Statuses: []string{"planned"}, TargetCurrencyCode: "EUR", Page: 1, PageSize: 200}
	var result []*pb.PaymentOccurrence
	for {
		page, err := h.payments.api.ListPaymentOccurrences(paymentContext(ctx, s), req)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Occurrences {
			if paymentDue(o, now, earliestHour) {
				result = append(result, o)
			}
		}
		if len(page.Occurrences) == 0 || req.Page*req.PageSize >= page.Total {
			return result, nil
		}
		req.Page++
	}
}

func paymentDue(o *pb.PaymentOccurrence, now time.Time, hour int) bool {
	loc, err := time.LoadLocation(o.GetTimezone())
	if err != nil || o.GetStatus() != "planned" {
		return false
	}
	local := now.In(loc)
	return local.Format(time.DateOnly) == o.DueDate && local.Hour() >= hour
}

func (h *Handler) sendPaymentCard(ctx context.Context, s *repository.UserSession, o *pb.PaymentOccurrence, notify bool) error {
	args := []any{s.TelegramID, s.UserID, s.TenantID, o.Id}
	var id int64
	err := h.payments.db.QueryRowContext(ctx, `INSERT INTO payment_cards(telegram_id,user_id,tenant_id,occurrence_id,version)
		VALUES(?,?,?,?,?) ON CONFLICT(telegram_id,user_id,tenant_id,occurrence_id,version) DO UPDATE SET version=excluded.version RETURNING id`, append(args, o.Version)...).Scan(&id)
	if err != nil {
		return err
	}
	delivery := append(args, o.DueDate)
	if notify {
		result, err := h.payments.db.ExecContext(ctx, `INSERT INTO payment_deliveries(telegram_id,user_id,tenant_id,occurrence_id,due_date)
			SELECT ?,?,?,?,? WHERE EXISTS (
				SELECT 1 FROM payment_reminder_preferences p JOIN user_sessions s USING(telegram_id,user_id,tenant_id)
				WHERE p.telegram_id=? AND p.user_id=? AND p.tenant_id=?)
			ON CONFLICT DO NOTHING`, append(delivery, s.TelegramID, s.UserID, s.TenantID)...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if n == 0 || err != nil {
			return err
		}
	}
	text, kb := paymentCard(h.userLocale(ctx, s.TelegramID), id, o)
	msg := tg.NewMessage(s.TelegramID, text)
	msg.ReplyMarkup = kb
	_, err = h.bot.Send(msg)
	if notify && err != nil {
		var rejected *tg.Error
		// An explicit Telegram rejection is safe to retry. A lost response may already have delivered the card.
		if errors.As(err, &rejected) && rejected.Code == 429 {
			_, e := h.payments.db.ExecContext(ctx, `DELETE FROM payment_deliveries WHERE telegram_id=? AND user_id=? AND tenant_id=? AND occurrence_id=? AND due_date=?`, delivery...)
			if e != nil {
				return e
			}
		}
		return fmt.Errorf("payment reminder delivery failed")
	}
	return err
}

func (h *Handler) showTodayPayments(ctx context.Context, m *tg.Message) {
	if m.From == nil || m.Chat == nil || m.Chat.ID != m.From.ID {
		return
	}
	chat := m.From.ID
	locale := h.userLocale(ctx, chat)
	s, ok := h.getSessionWithErrorHandling(ctx, chat, chat)
	if !ok || s == nil {
		return
	}
	if h.payments != nil {
		settings, e := h.reminderSettings(ctx, s, m, locale)
		if e != nil {
			_, _ = h.bot.Send(tg.NewMessage(chat, tr(locale, "Настройки недоступны.", "Settings unavailable.")))
			return
		}
		if m.CommandArguments() != "" {
			_, _ = h.bot.Send(tg.NewMessage(chat, settings))
			return
		}
		items, err := h.todayPayments(ctx, s, time.Now(), 0)
		if err == nil {
			if len(items) == 0 {
				settings = tr(locale, "На сегодня неоплаченных платежей нет.", "No unpaid payments due today.") + "\n\n" + settings
			}
			_, _ = h.bot.Send(tg.NewMessage(chat, settings))
			for _, o := range items {
				if err = h.sendPaymentCard(ctx, s, o, false); err != nil {
					break
				}
			}
			if err == nil {
				return
			}
		}
	}
	_, _ = h.bot.Send(tg.NewMessage(chat, tr(locale, "Не удалось загрузить платежи.", "Could not load payments.")))
}

func (h *Handler) RunPaymentReminders(ctx context.Context) {
	if h.payments == nil {
		return
	}
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		if err := h.dispatchReminders(ctx); err != nil && ctx.Err() == nil {
			h.logger.Warn("payment reminder check failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type paymentRecipient struct {
	telegramID   int64
	user, tenant string
	hour         int
}

func (h *Handler) dispatchReminders(ctx context.Context) error {
	rows, err := h.payments.db.QueryContext(ctx, `SELECT p.telegram_id,p.user_id,p.tenant_id,p.local_hour
		FROM payment_reminder_preferences p JOIN user_sessions s USING(telegram_id,user_id,tenant_id)
		WHERE s.refresh_token_expires_at>CURRENT_TIMESTAMP`)
	if err != nil {
		return err
	}
	var recipients []paymentRecipient
	for rows.Next() {
		var r paymentRecipient
		if err := rows.Scan(&r.telegramID, &r.user, &r.tenant, &r.hour); err != nil {
			_ = rows.Close()
			return err
		}
		recipients = append(recipients, r)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, r := range recipients {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := h.remindRecipient(ctx, r); err != nil && ctx.Err() == nil {
			h.logger.Warn("could not check or deliver a payment reminder", zap.Error(err))
		}
	}
	return nil
}

func (h *Handler) remindRecipient(ctx context.Context, r paymentRecipient) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	s, err := h.auth.GetSession(ctx, r.telegramID)
	if err != nil {
		return err
	}
	if s == nil || s.TenantID != r.tenant || s.UserID != r.user {
		return nil
	}
	items, err := h.todayPayments(ctx, s, time.Now(), r.hour)
	if err != nil {
		return err
	}
	for _, o := range items {
		// Recheck the local date after RPCs and immediately before delivery.
		if !paymentDue(o, time.Now(), r.hour) {
			continue
		}
		if err := h.sendPaymentCard(ctx, s, o, true); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) reminderSettings(ctx context.Context, s *repository.UserSession, m *tg.Message, locale string) (string, error) {
	args := strings.Fields(m.CommandArguments())
	scope := []any{s.TelegramID, s.UserID, s.TenantID}
	if len(args) == 1 && args[0] == "off" {
		_, err := h.payments.db.ExecContext(ctx, `DELETE FROM payment_reminder_preferences WHERE telegram_id=? AND user_id=? AND tenant_id=?`, scope...)
		return tr(locale, "Напоминания выключены.", "Reminders off."), err
	}
	if len(args) > 0 {
		if len(args) == 2 && args[0] == "on" {
			hour, e := strconv.Atoi(args[1])
			if e == nil && hour >= 0 && hour <= 23 {
				_, err := h.payments.db.ExecContext(ctx, `INSERT INTO payment_reminder_preferences(telegram_id,user_id,tenant_id,local_hour) VALUES(?,?,?,?)
					ON CONFLICT(telegram_id,user_id,tenant_id) DO UPDATE SET local_hour=excluded.local_hour`, append(scope, hour)...)
				return fmt.Sprintf(tr(locale, "Напоминания включены на %02d:00 по часовому поясу платежа.", "Reminders set for %02d:00 in the payment timezone."), hour), err
			}
		}
		return tr(locale, "Укажите час от 0 до 23, например /payments on 9. Отключить — /payments off.", "Choose an hour from 0 to 23, e.g. /payments on 9. Disable with /payments off."), nil
	}
	var hour int
	err := h.payments.db.QueryRowContext(ctx, `SELECT local_hour FROM payment_reminder_preferences WHERE telegram_id=? AND user_id=? AND tenant_id=?`, scope...).Scan(&hour)
	if errors.Is(err, sql.ErrNoRows) {
		return tr(locale, "Включить напоминания: /payments on 9 (час можно изменить).", "Enable reminders with /payments on 9 (choose your hour)."), nil
	}
	return fmt.Sprintf(tr(locale, "Напоминания: %02d:00 · Отключить: /payments off", "Reminders: %02d:00 · Disable: /payments off"), hour), err
}
