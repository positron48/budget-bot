package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"budget-bot/internal/bot/ui"
	"budget-bot/internal/domain"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

type amountEdit struct {
	prompt, receipt, reply      int
	txID, opID, previousAccount string
	version, minor              int64
	currency, account           string
}

func editableAmount(s *repository.UserSession, tx *pb.Transaction) bool {
	return s != nil && tx.GetId() != "" && tx.GetUserId() == s.UserID && tx.GetTenantId() == s.TenantID &&
		tx.GetAmount().GetMinorUnits() > 0 && tx.GetRefundOf() == "" && tx.GetRefundedMinorUnits() == 0
}

func editReceiptKeyboard(locale, id string) tg.InlineKeyboardMarkup {
	return tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Исправить", "Edit amount"), "edit:receipt:"+id)))
}

func (h *Handler) loadAmountEdit(ctx context.Context, chat int64, s *repository.UserSession, prompt int) (amountEdit, error) {
	e := amountEdit{prompt: prompt}
	err := h.receiptDB.QueryRowContext(ctx, `SELECT transaction_id,operation_id,receipt_message,expected_version,expected_account,reply_id,minor,currency,account FROM amount_edits WHERE telegram_id=? AND prompt_id=? AND tenant_id=? AND user_id=?`,
		chat, prompt, s.TenantID, s.UserID).Scan(&e.txID, &e.opID, &e.receipt, &e.version, &e.previousAccount, &e.reply, &e.minor, &e.currency, &e.account)
	return e, err
}

func (h *Handler) handleAmountEditCallback(ctx context.Context, cb *tg.CallbackQuery) {
	if cb.From == nil || cb.Message == nil || cb.Message.Chat == nil {
		return
	}
	chat := cb.From.ID
	locale := h.userLocale(ctx, chat)
	answer := tr(locale, "Операция недоступна. Откройте /recent в личном чате.", "Transaction unavailable. Open /recent in private chat.")
	defer func() { _, _ = h.bot.Request(tg.NewCallback(cb.ID, answer)) }()
	if cb.Message.Chat.ID != chat || h.receiptDB == nil {
		return
	}
	s, err := h.auth.GetSession(ctx, chat)
	if err != nil || s == nil {
		return
	}
	data := strings.Split(cb.Data, ":")
	if len(data) == 3 {
		e := amountEdit{txID: data[2], receipt: cb.Message.MessageID}
		switch data[1] {
		case "op":
			if h.opCtxs == nil {
				return
			}
			op, err := h.opCtxs.Get(ctx, data[2])
			if err != nil || op == nil || op.TelegramID != chat || op.TenantID != s.TenantID || op.TransactionID == nil {
				return
			}
			e.txID, e.opID = *op.TransactionID, op.OpID
		case "recent":
			// Keep the recent list intact and refresh the original receipt when available.
			e.receipt = 0
			err := h.receiptDB.QueryRowContext(ctx, `SELECT op_id, COALESCE(confirmation_message_id,0) FROM operation_contexts
                WHERE telegram_id=? AND tenant_id=? AND transaction_id=? LIMIT 1`, chat, s.TenantID, e.txID).Scan(&e.opID, &e.receipt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return
			}
		case "receipt":
		default:
			return
		}
		tx, err := h.txClient.GetTransaction(ctx, s.TenantID, e.txID, s.AccessToken)
		if err != nil || tx.GetId() != e.txID || !editableAmount(s, tx) {
			if err == nil && tx.GetUserId() == s.UserID && tx.GetTenantId() == s.TenantID && tx.GetRefundedMinorUnits() > 0 {
				answer = tr(locale, "У покупки есть возврат. Её сумму изменить нельзя.", "This purchase has a refund and its amount is locked.")
			}
			return
		}
		if h.askAmountEdit(ctx, chat, s, tx, e, locale, "") {
			answer = ""
		}
		return
	}
	if len(data) != 4 {
		return
	}
	prompt, err := strconv.Atoi(data[2])
	if err != nil {
		return
	}
	reply, err := strconv.Atoi(data[3])
	if err != nil || reply <= 0 {
		return
	}
	e, err := h.loadAmountEdit(ctx, chat, s, prompt)
	if err != nil || e.reply != reply {
		return
	}
	switch data[1] {
	case "cancel":
		res, err := h.receiptDB.ExecContext(ctx, `DELETE FROM amount_edits WHERE telegram_id=? AND prompt_id=? AND reply_id=? AND saving=0`, chat, prompt, reply)
		if err != nil {
			return
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return
		}
		_, _ = h.bot.Request(tg.NewEditMessageText(chat, cb.Message.MessageID, tr(locale, "Исправление отменено.", "Edit cancelled.")))
		answer = ""
	case "save":
		answer = h.saveAmountEdit(ctx, chat, cb.Message.MessageID, s, e, locale)
	}
}

const editPromptRU = "Исправление операции · "
const editPromptEN = "Edit transaction · "

func (h *Handler) askAmountEdit(ctx context.Context, chat int64, s *repository.UserSession, tx *pb.Transaction, e amountEdit, locale, hint string) bool {
	text := tr(locale, editPromptRU, editPromptEN) + tx.Comment + "\n" + displayPaymentAmount(tx.Amount.MinorUnits, tx.Amount.CurrencyCode) + accountLine(locale, tx) + "\n"
	if hint != "" {
		text += hint + "\n"
	}
	text += tr(locale, "Ответьте новой суммой, например 6,02. Для смены валюты укажите её вместе с суммой, например 6,02 $.", "Reply with the new amount, e.g. 6.02. To change currency, include it with the amount, e.g. 6.02 USD.")
	msg := tg.NewMessage(chat, text)
	msg.ReplyMarkup = tg.ForceReply{ForceReply: true, Selective: true}
	sent, err := h.bot.Send(msg)
	if err != nil {
		return false
	}
	_, err = h.receiptDB.ExecContext(ctx, `INSERT INTO amount_edits(telegram_id,prompt_id,tenant_id,user_id,transaction_id,operation_id,receipt_message,expected_version,expected_account) VALUES(?,?,?,?,?,?,?,?,?)`,
		chat, sent.MessageID, s.TenantID, s.UserID, tx.Id, e.opID, e.receipt, tx.SplitVersion, tx.AssetAccountId)
	return err == nil
}

var editedMoneyPattern = regexp.MustCompile(`^([^0-9+.,\s-]+)?\s*([0-9]+(?:[.,][0-9]{1,2})?)\s*([^0-9\s]+)?$`)

func parseEditedMoney(input, original string) (int64, string, error) {
	parts := editedMoneyPattern.FindStringSubmatch(strings.TrimSpace(input))
	if parts == nil || parts[1] != "" && parts[3] != "" {
		return 0, "", fmt.Errorf("invalid amount")
	}
	token := parts[1] + parts[3]
	code := original
	if token != "" {
		code = receiptCurrency(token)
		if code == "" {
			var matched, extra string
			code, matched, extra = NewCurrencyParser().ParseCurrency(token)
			if extra != "" || matched != token {
				return 0, "", fmt.Errorf("invalid currency")
			}
		}
		if code == "" || code == "CONFLICT" {
			return 0, "", fmt.Errorf("invalid currency")
		}
	}
	minor, err := parsePaymentAmount(parts[2])
	return minor, code, err
}

func (h *Handler) handleAmountEditReply(ctx context.Context, msg *tg.Message) bool {
	target := msg.ReplyToMessage
	if target == nil || target.From == nil || target.From.ID != h.bot.Self.ID || (!strings.HasPrefix(target.Text, editPromptRU) && !strings.HasPrefix(target.Text, editPromptEN)) {
		return false
	}
	// Always consume a reply to an edit prompt, even after logout or a restart.
	if msg.Chat == nil || msg.From == nil || msg.Chat.ID != msg.From.ID || h.receiptDB == nil {
		return true
	}
	chat := msg.From.ID
	locale := h.userLocale(ctx, chat)
	say := func(ru, en string) { _, _ = h.bot.Send(tg.NewMessage(chat, tr(locale, ru, en))) }
	s, ok := h.getSessionWithErrorHandling(ctx, chat, chat)
	if !ok || s == nil {
		return true
	}
	e, err := h.loadAmountEdit(ctx, chat, s, target.MessageID)
	if err != nil {
		say("Откройте «Исправить» ещё раз.", "Open Edit amount again.")
		return true
	}
	tx, err := h.txClient.GetTransaction(ctx, s.TenantID, e.txID, s.AccessToken)
	if err != nil || tx.GetId() != e.txID || !editableAmount(s, tx) || tx.SplitVersion != e.version || tx.AssetAccountId != e.previousAccount {
		say("Операция изменилась или недоступна. Откройте «Исправить» ещё раз.", "Transaction changed or unavailable. Open Edit amount again.")
		return true
	}
	amount, code, err := parseEditedMoney(msg.Text, tx.Amount.CurrencyCode)
	if err != nil {
		h.askAmountEdit(ctx, chat, s, tx, e, locale, tr(locale, "Проверьте сумму и валюту.", "Check the amount and currency."))
		return true
	}
	if len(tx.CategoryParts) > 0 {
		remaining := amount
		for _, p := range tx.CategoryParts {
			remaining -= p.MinorUnits
		}
		if code != tx.Amount.CurrencyCode || remaining <= 0 {
			say("Сначала измените разбивку чека. Суммы категорий должны помещаться в итог, а валюта всех частей должна совпадать.", "Adjust the receipt split first. The total must cover its categories, and all parts must use the same currency.")
			return true
		}
	}
	account, name := tx.AssetAccountId, tx.AssetAccountName
	if code != tx.Amount.CurrencyCode {
		if h.accounts == nil {
			say("Счета недоступны. Повторите ответ позже.", "Accounts unavailable. Reply again later.")
			return true
		}
		options, err := h.accounts.List(ctx, s.TenantID, s.AccessToken)
		if err != nil {
			say("Не удалось загрузить счета. Повторите ответ позже.", "Could not load accounts. Reply again later.")
			return true
		}
		account, name = "", ""
		for _, opt := range options {
			if opt.GetCurrencyCode() == code && opt.GetIsDefault() {
				account, name = opt.GetAccountId(), opt.GetName()
				break
			}
		}
	}
	res, err := h.receiptDB.ExecContext(ctx, `UPDATE amount_edits SET reply_id=?,minor=?,currency=?,account=? WHERE telegram_id=? AND prompt_id=? AND saving=0 AND reply_id<=?`, msg.MessageID, amount, code, account, chat, e.prompt, msg.MessageID)
	if err != nil {
		say("Не удалось подготовить исправление. Повторите ответ.", "Could not prepare the edit. Reply again.")
		return true
	}
	if n, _ := res.RowsAffected(); n != 1 {
		say("Откройте «Исправить» ещё раз.", "Open Edit amount again.")
		return true
	}
	ref := fmt.Sprintf(":%d:%d", e.prompt, msg.MessageID)
	accountDetail := accountLine(locale, &pb.Transaction{AssetAccountName: name})
	if tx.AssetAccountId != "" && account == "" {
		accountDetail = "\n" + tr(locale, "Счёт: Без счёта", "Account: No account")
	}
	preview := tg.NewMessage(chat, tx.Comment+"\n"+displayPaymentAmount(tx.Amount.MinorUnits, tx.Amount.CurrencyCode)+" → "+displayPaymentAmount(amount, code)+accountDetail)
	if tx.PaymentOccurrenceId != "" {
		preview.Text += "\n" + tr(locale, "После изменения проверьте привязанный регулярный платёж.", "Review the linked recurring payment after editing.")
	}
	preview.ReplyMarkup = tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Сохранить", "Save"), "edit:save"+ref), tg.NewInlineKeyboardButtonData(tr(locale, "Отмена", "Cancel"), "edit:cancel"+ref)))
	_, _ = h.bot.Send(preview)
	return true
}

func (h *Handler) saveAmountEdit(ctx context.Context, chat int64, message int, s *repository.UserSession, e amountEdit, locale string) string {
	stale := tr(locale, "Операция изменилась или недоступна. Откройте «Исправить» ещё раз.", "Transaction changed or unavailable. Open Edit amount again.")
	retry := tr(locale, "Сохранение не подтверждено. Нажмите «Сохранить» ещё раз.", "Save not confirmed. Tap Save again.")
	res, err := h.receiptDB.ExecContext(ctx, `UPDATE amount_edits SET saving=1 WHERE telegram_id=? AND prompt_id=? AND reply_id=?`, chat, e.prompt, e.reply)
	if err != nil {
		return retry
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return stale
	}
	tx, err := h.txClient.GetTransaction(ctx, s.TenantID, e.txID, s.AccessToken)
	if err != nil {
		return retry
	}
	if tx.GetId() != e.txID || !editableAmount(s, tx) {
		return stale
	}
	// A previous tap may have committed before the server response was lost.
	matches := tx.Amount.CurrencyCode == e.currency && tx.Amount.MinorUnits == e.minor && tx.AssetAccountId == e.account
	if !matches {
		if tx.SplitVersion != e.version || tx.AssetAccountId != e.previousAccount {
			return stale
		}
		req := &pb.UpdateTransactionRequest{Id: e.txID, ExpectedSplitVersion: &e.version, ExpectedAssetAccountId: &e.previousAccount,
			Transaction: &pb.Transaction{Amount: &pb.Money{CurrencyCode: e.currency, MinorUnits: e.minor}, AssetAccountId: e.account},
			UpdateMask:  &fieldmaskpb.FieldMask{Paths: []string{"amount", "asset_account_id"}}}
		tx, err = h.txClient.UpdateTransactionAmount(ctx, s.TenantID, s.AccessToken, req)
		switch status.Code(err) {
		case codes.Aborted:
			return stale
		case codes.InvalidArgument, codes.FailedPrecondition, codes.NotFound:
			return tr(locale, "Исправление отклонено. Проверьте курс, счёт и ограничения покупки.", "Edit rejected. Check the exchange rate, account and purchase restrictions.")
		}
		if err != nil || tx.GetAmount() == nil {
			return retry
		}
	}
	h.showEditedAmount(ctx, chat, message, s, e, tx, locale)
	_, _ = h.receiptDB.ExecContext(ctx, `DELETE FROM amount_edits WHERE telegram_id=? AND prompt_id=?`, chat, e.prompt)
	return tr(locale, "Сохранено", "Saved")
}

func (h *Handler) showEditedAmount(ctx context.Context, chat int64, message int, s *repository.UserSession, e amountEdit, tx *pb.Transaction, locale string) {
	kind := domain.TransactionExpense
	if tx.Type == pb.TransactionType_TRANSACTION_TYPE_INCOME {
		kind = domain.TransactionIncome
	}
	name := tx.CategoryId
	kb := editReceiptKeyboard(locale, tx.Id)
	if e.opID != "" && h.opCtxs != nil {
		op, err := h.opCtxs.Get(ctx, e.opID)
		if err == nil && op != nil {
			kb = ui.CreatePostSelectionKeyboard(op.SelectionSource, e.opID, locale, kind == domain.TransactionExpense, h.canChangeAccount(ctx, s, tx))
			if op.CategoryIDSelected != nil && *op.CategoryIDSelected == name && op.CategoryNameSelected != nil {
				name = *op.CategoryNameSelected
			}
		}
	}
	if name == tx.CategoryId && len(tx.CategoryParts) == 0 {
		cats, _ := h.categories.ListCategories(ctx, s.TenantID, s.AccessToken, kind, locale)
		for _, cat := range cats {
			if cat.ID == name {
				name = cat.Name
				break
			}
		}
	}
	text := txTypeLabel(string(kind), locale) + " · " + displayPaymentAmount(tx.Amount.MinorUnits, tx.Amount.CurrencyCode) + " — " + tx.Comment + "\n" + tr(locale, "Категория: ", "Category: ") + name
	text = "✓ " + h.receiptDetails(ctx, s, tx, locale, text)
	_, err := h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, message, text, kb))
	if e.receipt != 0 && e.receipt != message {
		_, _ = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, e.receipt, text, kb))
	}
	if err != nil {
		msg := tg.NewMessage(chat, text)
		msg.ReplyMarkup = kb
		_, _ = h.bot.Send(msg)
	}
}
