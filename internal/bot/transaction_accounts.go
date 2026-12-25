package bot

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	"budget-bot/internal/bot/ui"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func accountLine(locale string, tx *pb.Transaction) string {
	name := tx.GetAssetAccountName()
	if name == "" {
		return ""
	}
	return "\n" + tr(locale, "Счёт: ", "Account: ") + name
}

// Only offer a change if the transaction is linked or has an eligible account.
func (h *Handler) canChangeAccount(ctx context.Context, s *repository.UserSession, tx *pb.Transaction) bool {
	if tx.GetAssetAccountId() != "" {
		return true
	}
	currency := tx.GetAmount().GetCurrencyCode()
	if h.accounts == nil || s == nil || currency == "" {
		return false
	}
	options, err := h.accounts.List(ctx, s.TenantID, s.AccessToken)
	if err != nil {
		return false
	}
	for _, a := range options {
		if a.GetCurrencyCode() == currency && a.GetAccountId() != "" {
			return true
		}
	}
	return false
}

// A mapping change leaves the rest of the original receipt actions intact.
func hasAccountAction(message *tg.Message) bool {
	if message.ReplyMarkup != nil {
		for _, row := range message.ReplyMarkup.InlineKeyboard {
			for _, b := range row {
				if b.CallbackData != nil && strings.HasPrefix(*b.CallbackData, "acct:edit:") {
					return true
				}
			}
		}
	}
	return false
}

// Bind settings buttons to both the Telegram user and the currently signed-in budget member.
func accountScope(s *repository.UserSession, telegramID int64) string {
	hash := sha256.Sum256([]byte(fmt.Sprintf("%d/%s/%s", telegramID, s.UserID, s.TenantID)))
	return base64.RawURLEncoding.EncodeToString(hash[:12])
}

func accountSettingsMenu(locale, scope string, options []*pb.TransactionAccountOption) (string, tg.InlineKeyboardMarkup) {
	title := tr(locale, "Мои счета по умолчанию", "My default accounts")
	names := make(map[string]string)
	var currencies []string
	for _, a := range options {
		code := a.GetCurrencyCode()
		if _, seen := names[code]; !seen {
			names[code] = tr(locale, "Без счёта", "No account")
			currencies = append(currencies, code)
		}
		if a.GetIsDefault() {
			names[code] = a.GetName()
		}
	}
	sort.Strings(currencies)
	var rows [][]tg.InlineKeyboardButton
	for _, code := range currencies {
		rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(code+" · "+names[code], "acct:currency:"+scope+":"+code)))
	}
	if len(currencies) == 0 {
		title += "\n" + tr(locale, "Добавьте денежный счёт с начальным остатком в веб-бюджете.", "Add an account with an opening balance in the web app.")
	}
	return title, tg.NewInlineKeyboardMarkup(append(rows, settingsBack(locale))...)
}

func accountChoices(locale, currency, prefix, selected string, options []*pb.TransactionAccountOption) [][]tg.InlineKeyboardButton {
	var rows [][]tg.InlineKeyboardButton
	for _, a := range options {
		if a.GetCurrencyCode() != currency {
			continue
		}
		id := ui.ShortID(a.GetAccountId())
		if id == "" {
			continue
		}
		label := a.GetName()
		if a.GetAccountId() == selected {
			label = "✓ " + label
		}
		rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(label, prefix+id)))
	}
	label := tr(locale, "Без счёта", "No account")
	if selected == "" {
		label = "✓ " + label
	}
	return append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(label, prefix+"-")))
}

func (h *Handler) handleAccountCallback(ctx context.Context, cb *tg.CallbackQuery) {
	if cb.From == nil || cb.Message == nil || cb.Message.Chat == nil {
		return
	}
	locale := h.userLocale(ctx, cb.From.ID)
	answer := tr(locale, "Выбор недоступен. Откройте меню ещё раз.", "Selection unavailable. Open the menu again.")
	defer func() { _, _ = h.bot.Request(tg.NewCallback(cb.ID, answer)) }()
	parts := strings.Split(cb.Data, ":")
	if len(parts) < 3 || h.accounts == nil {
		return
	}
	s, err := h.auth.GetSession(ctx, cb.From.ID)
	if err != nil || s == nil {
		answer = tr(locale, "Сначала выполните /login", "Please use /login first")
		return
	}
	var applied bool
	switch parts[1] {
	case "currency", "set", "settings":
		applied = h.accountSettingsCallback(ctx, cb, parts, s, locale)
	case "edit", "pick", "back":
		applied = h.operationAccountCallback(ctx, cb, parts, s, locale)
	}
	if applied {
		answer = ""
	}
}

func (h *Handler) accountSettingsCallback(ctx context.Context, cb *tg.CallbackQuery, parts []string, s *repository.UserSession, locale string) bool {
	scope := accountScope(s, cb.From.ID)
	if parts[2] != scope {
		return false
	}
	switch parts[1] {
	case "set":
		if len(parts) != 5 {
			return false
		}
		account, ok := decodeAccountChoice(parts[4])
		if !ok {
			return false
		}
		if err := h.accounts.SetDefault(ctx, s.TenantID, s.AccessToken, parts[3], account); err != nil {
			return false
		}
	case "currency":
		if len(parts) != 4 {
			return false
		}
	case "settings":
		if len(parts) != 3 {
			return false
		}
	}
	options, err := h.accounts.List(ctx, s.TenantID, s.AccessToken)
	if err != nil {
		return false
	}
	title, kb := accountSettingsMenu(locale, scope, options)
	if parts[1] == "currency" {
		currency := parts[3]
		selected := ""
		for _, a := range options {
			if a.GetCurrencyCode() == currency && a.GetIsDefault() {
				selected = a.GetAccountId()
				break
			}
		}
		title = tr(locale, "Счёт по умолчанию для ", "Default account for ") + currency
		rows := accountChoices(locale, currency, "acct:set:"+scope+":"+currency+":", selected, options)
		rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Назад", "Back"), "acct:settings:"+scope)))
		kb = tg.NewInlineKeyboardMarkup(rows...)
	}
	edit := tg.NewEditMessageTextAndMarkup(cb.Message.Chat.ID, cb.Message.MessageID, title, kb)
	_, err = h.bot.Request(edit)
	return err == nil
}

func decodeAccountChoice(value string) (string, bool) {
	if value == "-" {
		return "", true
	}
	return ui.ExpandID(value)
}

func (h *Handler) operationAccountCallback(ctx context.Context, cb *tg.CallbackQuery, parts []string, s *repository.UserSession, locale string) bool {
	if h.opCtxs == nil {
		return false
	}
	opID := parts[2]
	if parts[1] == "pick" {
		if len(parts) != 4 {
			return false
		}
		var ok bool
		opID, ok = ui.ExpandID(parts[2])
		if !ok {
			return false
		}
	} else if len(parts) != 3 {
		return false
	}
	op, err := h.opCtxs.Get(ctx, opID)
	if err != nil || op.TelegramID != cb.From.ID || op.TenantID != s.TenantID || op.TransactionID == nil {
		return false
	}
	tx, err := h.txClient.GetTransaction(ctx, s.TenantID, *op.TransactionID, s.AccessToken)
	if err != nil || tx.GetUserId() != s.UserID || tx.GetTenantId() != s.TenantID {
		return false
	}
	chat, id := cb.Message.Chat.ID, cb.Message.MessageID
	if parts[1] == "edit" {
		options, err := h.accounts.List(ctx, s.TenantID, s.AccessToken)
		if err != nil {
			return false
		}
		rows := accountChoices(locale, tx.GetAmount().GetCurrencyCode(), "acct:pick:"+ui.ShortID(opID)+":", tx.GetAssetAccountId(), options)
		rows = append(rows, tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "Назад", "Back"), "acct:back:"+opID)))
		_, err = h.bot.Request(tg.NewEditMessageReplyMarkup(chat, id, tg.NewInlineKeyboardMarkup(rows...)))
		return err == nil
	}
	if parts[1] == "pick" {
		account, ok := decodeAccountChoice(parts[3])
		if !ok {
			return false
		}
		tx, err = h.txClient.UpdateTransactionAccount(ctx, s.TenantID, *op.TransactionID, account, s.AccessToken)
		if err != nil {
			return false
		}
	}
	category := tx.GetCategoryId()
	if op.CategoryIDSelected != nil && *op.CategoryIDSelected == category && op.CategoryNameSelected != nil {
		category = *op.CategoryNameSelected
	}
	text := fmt.Sprintf("%s %.2f %s — %s\n%s: %s",
		txTypeLabel(op.TxType, locale), float64(tx.GetAmount().GetMinorUnits())/100, tx.GetAmount().GetCurrencyCode(), tx.GetComment(),
		tr(locale, "Категория", "Category"), category)
	text = h.receiptDetails(ctx, s, tx, locale, text)
	_, err = h.bot.Request(tg.NewEditMessageTextAndMarkup(chat, id, text, ui.CreatePostSelectionKeyboard(op.SelectionSource, opID, locale, op.TxType == "expense", h.canChangeAccount(ctx, s, tx))))
	return err == nil
}
