package bot

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"budget-bot/internal/bot/ui"
	pb "budget-bot/internal/pb/budget/v1"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.uber.org/zap"
)

func (h *Handler) showAssets(ctx context.Context, m *tg.Message) {
	if m.From == nil || m.Chat == nil {
		return
	}
	locale := h.userLocale(ctx, m.From.ID)
	if !privateChat(m.Chat, m.From) {
		_, _ = h.bot.Send(tg.NewMessage(m.Chat.ID, tr(locale, "Откройте /assets в личном чате с ботом.", "Use /assets in a private chat with the bot.")))
		return
	}
	s, err := h.auth.GetSession(ctx, m.From.ID)
	if err != nil || s == nil {
		_, _ = h.bot.Send(tg.NewMessage(m.Chat.ID, tr(locale, "Чтобы посмотреть остатки, войдите через /login.", "Sign in with /login to see balances.")))
		return
	}
	accounts, ok := h.assetAccounts(ctx, s)
	if !ok {
		_, _ = h.bot.Send(tg.NewMessage(m.Chat.ID, tr(locale, "Не удалось загрузить остатки. Попробуйте /assets позже.", "Could not load balances. Try /assets later.")))
		return
	}
	text, kb := assetPage(accounts, locale, accountScope(s, m.From.ID), 0)
	msg := tg.NewMessage(m.Chat.ID, text)
	msg.ParseMode, msg.ReplyMarkup, msg.DisableWebPagePreview = tg.ModeHTML, kb, true
	if _, err := h.bot.Send(msg); err != nil {
		h.logger.Warn("failed to send bank balances", zap.Error(err))
	}
}

func (h *Handler) assetAccounts(ctx context.Context, s *repository.UserSession) ([]*pb.AssetAccount, bool) {
	if h.accounts == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	accounts, err := h.accounts.ListAssetAccounts(ctx, s.TenantID, s.AccessToken)
	if err != nil {
		h.logger.Warn("failed to load account balances", zap.Error(err))
		return nil, false
	}
	return accounts, true
}

func (h *Handler) handleAssetCallback(ctx context.Context, cb *tg.CallbackQuery) {
	if cb.Message == nil || !privateChat(cb.Message.Chat, cb.From) {
		_, _ = h.bot.Request(tg.NewCallback(cb.ID, ""))
		return
	}
	locale := h.userLocale(ctx, cb.From.ID)
	answer := tr(locale, "Откройте накопления заново через /assets.", "Reopen balances with /assets.")
	defer func() { _, _ = h.bot.Request(tg.NewCallback(cb.ID, answer)) }()
	parts := strings.Split(cb.Data, ":")
	if len(parts) != 3 {
		return
	}
	page, err := strconv.Atoi(parts[2])
	if err != nil || page < 0 {
		return
	}
	s, err := h.auth.GetSession(ctx, cb.From.ID)
	if err != nil || s == nil || parts[1] != accountScope(s, cb.From.ID) {
		return
	}
	answer = tr(locale, "Не удалось обновить остатки.", "Could not refresh balances.")
	accounts, ok := h.assetAccounts(ctx, s)
	if !ok {
		return
	}
	text, kb := assetPage(accounts, locale, parts[1], page)
	edit := tg.NewEditMessageTextAndMarkup(cb.Message.Chat.ID, cb.Message.MessageID, text, kb)
	edit.ParseMode, edit.DisableWebPagePreview = tg.ModeHTML, true
	if _, err := h.bot.Request(edit); err == nil {
		answer = ""
	} else if strings.Contains(err.Error(), "message is not modified") {
		answer = tr(locale, "Остатки не изменились", "Balances are up to date")
	}
}

func assetPage(accounts []*pb.AssetAccount, locale, scope string, page int) (string, tg.InlineKeyboardMarkup) {
	pages := assetPages(accounts, locale)
	page = min(page, len(pages)-1)
	title := tr(locale, "<b>Банковские счета</b>", "<b>Bank accounts</b>")
	if len(pages) > 1 {
		title += fmt.Sprintf(" · %d/%d", page+1, len(pages))
	}
	body := pages[page]
	if body == "" {
		body = tr(locale, "Нет банковских счетов с ненулевым остатком.", "No bank accounts with a non-zero balance.")
	}

	button := func(label string, index int) tg.InlineKeyboardButton {
		return tg.NewInlineKeyboardButtonData(label, fmt.Sprintf("assets:%s:%d", scope, index))
	}
	var nav []tg.InlineKeyboardButton
	if page > 0 {
		nav = append(nav, button("←", page-1))
	}
	nav = append(nav, button(tr(locale, "Обновить", "Refresh"), page))
	if page+1 < len(pages) {
		nav = append(nav, button("→", page+1))
	}
	return title + "\n\n" + body, tg.NewInlineKeyboardMarkup(nav)
}

// Filter before pagination so hidden accounts never take up a row or a page.
func assetPages(accounts []*pb.AssetAccount, locale string) []string {
	var pages []string
	var body strings.Builder
	count := 0
	for _, a := range accounts {
		if a.GetKind() != "bank" || a.GetArchived() {
			continue
		}
		var amounts []string
		for _, balance := range a.Balances {
			amount := balance.GetAmount()
			if amount.GetMinorUnits() != 0 {
				amounts = append(amounts, ui.Money(amount.MinorUnits, amount.CurrencyCode, locale))
			}
		}
		if len(amounts) == 0 {
			continue
		}
		name := strings.Join(strings.Fields(a.Name), " ")
		bank := strings.Join(strings.Fields(a.Institution), " ")
		if bank != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(bank)) {
			name += " (" + bank + ")"
		}
		line := html.EscapeString(name) + " · " + strings.Join(amounts, " / ")
		if count >= 12 || (count > 0 && body.Len()+len(line) > 3200) {
			pages = append(pages, body.String())
			body.Reset()
			count = 0
		}
		if count > 0 {
			body.WriteByte('\n')
		}
		body.WriteString(line)
		count++
	}
	return append(pages, body.String())
}
