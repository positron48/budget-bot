package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"budget-bot/internal/bot/ui"
	"budget-bot/internal/domain"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type splitReceipt struct {
	session    *repository.UserSession
	op         *repository.OperationContext
	tx         *pb.Transaction
	categories []*domain.Category
}

func (h *Handler) loadSplitReceipt(ctx context.Context, user int64, operation, locale string) (*splitReceipt, error) {
	s, err := h.auth.GetSession(ctx, user)
	if err != nil || s == nil {
		return nil, fmt.Errorf("no session")
	}
	op, err := h.opCtxs.Get(ctx, operation)
	if err != nil || op == nil || op.TelegramID != user || op.TenantID != s.TenantID || op.TransactionID == nil {
		return nil, fmt.Errorf("unavailable receipt")
	}
	t, err := h.txClient.GetTransaction(ctx, s.TenantID, *op.TransactionID, s.AccessToken)
	if err != nil || t.GetUserId() != s.UserID || t.GetTenantId() != s.TenantID || t.GetType() != pb.TransactionType_TRANSACTION_TYPE_EXPENSE || t.GetRefundOf() != "" || t.GetAmount().GetMinorUnits() <= 1 {
		return nil, fmt.Errorf("unavailable expense")
	}
	cats, err := h.categories.ListCategories(ctx, s.TenantID, s.AccessToken, domain.TransactionExpense, locale)
	if err != nil {
		return nil, err
	}
	return &splitReceipt{s, op, t, cats}, nil
}

func (r *splitReceipt) categoryLabel(id string) string {
	for _, c := range r.categories {
		if c.ID == id {
			return c.Name
		}
	}
	return id
}

func (r *splitReceipt) proposed(category string, amount int64) ([]*pb.TransactionCategoryPart, bool) {
	if category == r.tx.CategoryId || amount < 0 {
		return nil, false
	}
	remaining := r.tx.Amount.MinorUnits
	var result []*pb.TransactionCategoryPart
	var refunded int64
	var existing bool
	primaryRefund := r.tx.RefundedMinorUnits
	for _, p := range r.tx.CategoryParts {
		primaryRefund -= p.RefundedMinorUnits
		if p.CategoryId == category {
			existing = true
			refunded = p.RefundedMinorUnits
			continue
		}
		remaining -= p.MinorUnits
		result = append(result, &pb.TransactionCategoryPart{CategoryId: p.CategoryId, MinorUnits: p.MinorUnits})
	}
	if (!existing && amount == 0) || amount >= remaining || amount < refunded || remaining-amount < primaryRefund {
		return nil, false
	}
	if amount > 0 {
		result = append(result, &pb.TransactionCategoryPart{CategoryId: category, MinorUnits: amount})
	}
	return result, true
}

func (r *splitReceipt) summary(parts []*pb.TransactionCategoryPart) string {
	remaining := r.tx.Amount.MinorUnits
	var lines []string
	for _, p := range parts {
		remaining -= p.MinorUnits
		lines = append(lines, r.categoryLabel(p.CategoryId)+" · "+displayPaymentAmount(p.MinorUnits, r.tx.Amount.CurrencyCode))
	}
	head := []string{r.tx.Comment + " · " + displayPaymentAmount(r.tx.Amount.MinorUnits, r.tx.Amount.CurrencyCode),
		r.categoryLabel(r.tx.CategoryId) + " · " + displayPaymentAmount(remaining, r.tx.Amount.CurrencyCode)}
	return strings.Join(append(head, lines...), "\n")
}

// Keep the category breakdown visible when another receipt action edits its message.
func (h *Handler) receiptDetails(ctx context.Context, s *repository.UserSession, tx *pb.Transaction, locale, singleCategoryText string) string {
	if len(tx.GetCategoryParts()) == 0 {
		return singleCategoryText + accountLine(locale, tx)
	}
	categories, _ := h.categories.ListCategories(ctx, s.TenantID, s.AccessToken, domain.TransactionExpense, locale)
	r := splitReceipt{tx: tx, categories: categories}
	return r.summary(tx.CategoryParts) + accountLine(locale, tx)
}

type splitPrompt struct {
	op, category, tenant, user, tx string
	version                        int64
}

func (h *Handler) getSplitPrompt(ctx context.Context, user int64, message int) (splitPrompt, error) {
	var p splitPrompt
	err := h.receiptDB.QueryRowContext(ctx, `SELECT operation_id,category_id,tenant_id,user_id,transaction_id,split_version
	  FROM split_prompts WHERE telegram_id=? AND message_id=?`, user, message).Scan(&p.op, &p.category, &p.tenant, &p.user, &p.tx, &p.version)
	return p, err
}

func (p splitPrompt) matches(r *splitReceipt) bool {
	return r.session.TenantID == p.tenant && r.session.UserID == p.user && r.tx.Id == p.tx && r.tx.SplitVersion == p.version
}

func (h *Handler) handleSplitCallback(ctx context.Context, cb *tg.CallbackQuery) {
	if cb.From == nil || cb.Message == nil || cb.Message.Chat == nil || cb.Message.Chat.ID != cb.From.ID {
		return
	}
	chat := cb.From.ID
	locale := h.userLocale(ctx, chat)
	answer := tr(locale, "Покупка изменилась или недоступна. Откройте разбивку заново.", "Receipt changed or unavailable. Reopen the split.")
	defer func() { _, _ = h.bot.Request(tg.NewCallback(cb.ID, answer)) }()
	data := strings.Split(cb.Data, ":")
	if h.receiptDB == nil || h.opCtxs == nil || len(data) < 3 {
		return
	}
	if data[1] == "cancel" {
		_, _ = h.bot.Request(tg.NewEditMessageText(chat, cb.Message.MessageID, tr(locale, "Разделение отменено.", "Split cancelled.")))
		answer = ""
		return
	}
	if data[1] == "save" && len(data) == 4 {
		prompt, e := strconv.Atoi(data[2])
		if e != nil {
			return
		}
		amount, e := strconv.ParseInt(data[3], 10, 64)
		if e != nil {
			return
		}
		p, e := h.getSplitPrompt(ctx, chat, prompt)
		if e != nil {
			return
		}
		r, e := h.loadSplitReceipt(ctx, chat, p.op, locale)
		if e != nil || !p.matches(r) {
			return
		}
		parts, ok := r.proposed(p.category, amount)
		if !ok {
			return
		}
		key := fmt.Sprintf("tg-split-%d-%d-%d", chat, prompt, amount)
		tx, e := h.txClient.SetSplit(ctx, r.session.TenantID, r.session.AccessToken, &pb.SetTransactionSplitRequest{Id: r.tx.Id, ExpectedVersion: r.tx.SplitVersion, CategoryParts: parts, RequestKey: key})
		if e != nil || tx == nil {
			return
		}
		r.tx = tx
		text := "✓ " + r.summary(tx.CategoryParts) + accountLine(locale, tx)
		kb := ui.CreatePostSelectionKeyboard(r.op.SelectionSource, r.op.OpID, locale, true, h.canChangeAccount(ctx, r.session, tx))
		_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, cb.Message.MessageID, text, kb))
		if original := r.op.ConfirmationMessageID; original != nil && *original != cb.Message.MessageID {
			_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, *original, text, kb))
		}
		answer = tr(locale, "Сохранено", "Saved")
		return
	}
	op, ok := ui.ExpandID(data[2])
	if !ok {
		return
	}
	r, e := h.loadSplitReceipt(ctx, chat, op, locale)
	if e != nil {
		return
	}
	switch data[1] {
	case "open":
		var rows [][]tg.InlineKeyboardButton
		for _, c := range r.categories {
			if c.ID == r.tx.CategoryId {
				continue
			}
			rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(c.Name, "sp:cat:"+data[2]+":"+ui.ShortID(c.ID))))
		}
		if len(rows) == 0 {
			answer = tr(locale, "Добавьте ещё одну категорию расходов.", "Add another expense category.")
			return
		}
		msg := tg.NewMessage(chat, r.summary(r.tx.CategoryParts)+"\n\n"+tr(locale, "Выберите категорию для части суммы.", "Choose a category for part of the amount."))
		msg.ReplyMarkup = tg.NewInlineKeyboardMarkup(rows...)
		_, e = h.bot.Send(msg)
	case "cat":
		if len(data) != 4 {
			return
		}
		cat, ok := ui.ExpandID(data[3])
		if !ok || cat == r.tx.CategoryId {
			return
		}
		found := false
		for _, c := range r.categories {
			if c.ID == cat {
				found = true
				break
			}
		}
		if !found {
			return
		}
		text := tr(locale, "Сумма для категории · ", "Amount for category · ") + r.categoryLabel(cat) + " (" + r.tx.Amount.CurrencyCode + ")"
		for _, p := range r.tx.CategoryParts {
			if p.CategoryId == cat {
				text += "\n" + tr(locale, "Введите 0, чтобы убрать эту строку.", "Enter 0 to remove this row.")
			}
		}
		msg := tg.NewMessage(chat, text)
		msg.ReplyMarkup = tg.ForceReply{ForceReply: true, Selective: true}
		sent, err := h.bot.Send(msg)
		if err != nil {
			return
		}
		_, e = h.receiptDB.ExecContext(ctx, `INSERT INTO split_prompts(telegram_id,message_id,tenant_id,user_id,operation_id,transaction_id,split_version,category_id) VALUES(?,?,?,?,?,?,?,?)`,
			chat, sent.MessageID, r.session.TenantID, r.session.UserID, op, r.tx.Id, r.tx.SplitVersion, cat)
	default:
		return
	}
	if e == nil {
		answer = ""
	}
}

func (h *Handler) handleSplitAmount(ctx context.Context, msg *tg.Message) bool {
	if h.receiptDB == nil || msg.From == nil || msg.Chat == nil || msg.Chat.ID != msg.From.ID || msg.ReplyToMessage == nil {
		return false
	}
	chat := msg.From.ID
	target := msg.ReplyToMessage
	p, e := h.getSplitPrompt(ctx, chat, target.MessageID)
	locale := h.userLocale(ctx, chat)
	reply := func(text string) { _, _ = h.bot.Send(tg.NewMessage(chat, text)) }
	if e != nil {
		if target.From != nil && target.From.ID == h.bot.Self.ID && (strings.HasPrefix(target.Text, "Сумма для категории · ") || strings.HasPrefix(target.Text, "Amount for category · ")) {
			reply(tr(locale, "Откройте разбивку заново.", "Reopen the receipt split."))
			return true
		}
		return false
	}
	r, e := h.loadSplitReceipt(ctx, chat, p.op, locale)
	if e != nil || !p.matches(r) {
		reply(tr(locale, "Покупка изменилась. Откройте разбивку заново.", "Receipt changed. Reopen the split."))
		return true
	}
	amount, err := parsePaymentAmount(msg.Text)
	if strings.TrimSpace(msg.Text) == "0" {
		amount, err = 0, nil
	}
	parts, ok := r.proposed(p.category, amount)
	if err != nil || !ok {
		reply(tr(locale, "Проверьте сумму. В исходной категории должен остаться остаток с учётом возвратов.", "Check the amount. Leave a remainder in the original category and account for any refunds."))
		return true
	}
	preview := tg.NewMessage(chat, r.summary(parts))
	preview.ReplyMarkup = tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(
		tg.NewInlineKeyboardButtonData(tr(locale, "Сохранить", "Save"), fmt.Sprintf("sp:save:%d:%d", target.MessageID, amount)),
		tg.NewInlineKeyboardButtonData(tr(locale, "Отмена", "Cancel"), "sp:cancel:0")))
	_, _ = h.bot.Send(preview)
	return true
}
