package bot

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"budget-bot/internal/bot/ui"
	"budget-bot/internal/domain"
	"budget-bot/internal/repository"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.uber.org/zap"
)

func privateChat(chat *tg.Chat, user *tg.User) bool {
	return chat != nil && user != nil && chat.ID > 0 && chat.ID == user.ID && (chat.Type == "" || chat.IsPrivate())
}

func (h *Handler) handleStart(ctx context.Context, update tg.Update) {
	m := update.Message
	locale := h.userLocale(ctx, m.From.ID)
	if !privateChat(m.Chat, m.From) {
		_, _ = h.bot.Send(tg.NewMessage(m.Chat.ID, tr(locale, "Откройте /menu в личном чате с ботом.", "Use /menu in a private chat with the bot.")))
		return
	}
	s, err := h.auth.GetSession(ctx, m.From.ID)
	if err != nil || s == nil {
		if strings.HasPrefix(m.Text, "/start") {
			h.startLogin(ctx, update)
			return
		}
		msg := tg.NewMessage(m.Chat.ID, tr(locale,
			"Войдите через /login, чтобы записывать траты и смотреть остатки. При первом входе мы создадим бюджет.\n\n/help — что умеет бот",
			"Sign in with /login to record expenses and check balances. Your first sign-in creates a budget.\n\n/help — how to use the bot"))
		msg.ReplyMarkup = tg.NewRemoveKeyboard(false)
		_, _ = h.bot.Send(msg)
		return
	}
	h.sendMainMenu(m.Chat.ID, locale, "")
}

func (h *Handler) sendMainMenu(chatID int64, locale, greeting string) {
	msg := tg.NewMessage(chatID, greeting+tr(locale,
		"Отправьте сумму и описание или фото чека.\n\n250 кофе\n+50000 зарплата\n\n/help — примеры и команды",
		"Send an amount and description or a receipt photo.\n\n250 coffee\n+50000 salary\n\n/help — examples and commands"))
	msg.ReplyMarkup = ui.CreateMainMenuKeyboard(locale)
	if _, err := h.bot.Send(msg); err != nil {
		h.logger.Warn("failed to send main menu", zap.Error(err))
	}
}

// A command opens a new message. Navigation replaces the content of that message.
func (h *Handler) showMenuPage(ctx context.Context, userID, chatID int64, editID int, section string) {
	locale := h.userLocale(ctx, userID)
	var text string
	var kb tg.InlineKeyboardMarkup
	if topic, ok := strings.CutPrefix(section, "help:"); ok {
		text, kb = helpPage(locale, topic)
	} else {
		text, kb = h.settingsPage(ctx, userID, locale, section, chatID == userID)
	}
	if editID != 0 {
		_, err := h.bot.Request(tg.NewEditMessageTextAndMarkup(chatID, editID, text, kb))
		if err != nil && !strings.Contains(err.Error(), "message is not modified") {
			h.logger.Warn("failed to update menu", zap.Error(err))
		}
		return
	}
	msg := tg.NewMessage(chatID, text)
	if len(kb.InlineKeyboard) != 0 {
		msg.ReplyMarkup = kb
	}
	if _, err := h.bot.Send(msg); err != nil {
		h.logger.Warn("failed to send menu", zap.Error(err))
	}
}

func (h *Handler) handleMenuCallback(ctx context.Context, cb *tg.CallbackQuery) {
	_, _ = h.bot.Request(tg.NewCallback(cb.ID, ""))
	if cb.Message == nil || cb.From == nil || cb.Message.Chat == nil {
		return
	}
	if strings.HasPrefix(cb.Data, "menu:") && !privateChat(cb.Message.Chat, cb.From) {
		return
	}
	h.showMenuPage(ctx, cb.From.ID, cb.Message.Chat.ID, cb.Message.MessageID, strings.TrimPrefix(cb.Data, "menu:"))
}

func settingsBack(locale string) []tg.InlineKeyboardButton {
	return tg.NewInlineKeyboardRow(tg.NewInlineKeyboardButtonData(tr(locale, "‹ Настройки", "‹ Settings"), "menu:settings"))
}

func (h *Handler) settingsPage(ctx context.Context, userID int64, locale, section string, private bool) (string, tg.InlineKeyboardMarkup) {
	withBack := func(kb tg.InlineKeyboardMarkup) tg.InlineKeyboardMarkup {
		if private {
			kb.InlineKeyboard = append(kb.InlineKeyboard, settingsBack(locale))
		}
		return kb
	}
	back := withBack(tg.InlineKeyboardMarkup{})
	switch section {
	case "language":
		return tr(locale, "Язык бота", "Bot language"), withBack(ui.CreateLanguageKeyboard())
	case "currency":
		return tr(locale, "Валюта операций, если вы не указали её в сообщении", "Currency for entries without an explicit currency"), withBack(ui.CreateCurrencyKeyboard())
	}

	s, err := h.auth.GetSession(ctx, userID)
	if err != nil || s == nil {
		if !private {
			return tr(locale, "Сначала выполните /login", "Sign in with /login first"), back
		}
		return tr(locale, "Войдите через /login, чтобы настроить бюджет.", "Use /login to access budget settings."),
			tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(
				tg.NewInlineKeyboardButtonData("Русский / English", "menu:language"),
				tg.NewInlineKeyboardButtonData(tr(locale, "Помощь", "Help"), "help:")))
	}
	switch section {
	case "accounts":
		if h.accounts != nil {
			options, err := h.accounts.List(ctx, s.TenantID, s.AccessToken)
			if err == nil {
				return accountSettingsMenu(locale, accountScope(s, userID), options)
			}
		}
		return tr(locale, "Не удалось загрузить счета.", "Could not load accounts."), back
	case "switch_tenant":
		list, err := h.tenants.ListTenants(ctx, s.AccessToken)
		if err != nil || len(list) == 0 {
			return tr(locale, "Не удалось загрузить бюджеты.", "Could not load budgets."), back
		}
		kb := ui.CreateTenantKeyboard(list)
		for i, t := range list {
			if t.ID == s.TenantID {
				kb.InlineKeyboard[i][0].Text = "✓ " + t.Name
			}
		}
		return tr(locale, "Выберите бюджет", "Choose a budget"), withBack(kb)
	case "categories":
		list, err := h.categories.ListCategories(ctx, s.TenantID, s.AccessToken, domain.TransactionExpense, locale)
		if err != nil {
			return tr(locale, "Не удалось загрузить категории.", "Could not load categories."), back
		}
		text := tr(locale, "Категории расходов", "Expense categories")
		if len(list) == 0 {
			text = tr(locale, "Категорий расходов пока нет.", "No expense categories yet.")
		}
		for _, c := range list {
			text += "\n" + strings.TrimSpace(c.Emoji+" "+c.Name)
		}
		help := tg.NewInlineKeyboardButtonData(tr(locale, "Как настроить категории", "How to manage categories"), "help:categories")
		return text, withBack(tg.NewInlineKeyboardMarkup(tg.NewInlineKeyboardRow(help)))
	}

	currency := "RUB"
	if h.prefs != nil {
		if pref, err := h.prefs.GetPreferences(ctx, userID); err == nil && pref != nil && pref.DefaultCurrency != "" {
			currency = pref.DefaultCurrency
		}
	}
	button := func(ru, en, data string) tg.InlineKeyboardButton {
		return tg.NewInlineKeyboardButtonData(tr(locale, ru, en), data)
	}
	return tr(locale, "Настройки", "Settings"), tg.NewInlineKeyboardMarkup(
		tg.NewInlineKeyboardRow(button("Счета по умолчанию", "Default accounts", "menu:accounts")),
		tg.NewInlineKeyboardRow(button("Валюта ввода · "+currency, "Entry currency · "+currency, "menu:currency"), button("Язык · RU", "Language · EN", "menu:language")),
		tg.NewInlineKeyboardRow(button("Сменить бюджет", "Switch budget", "menu:switch_tenant"), button("Категории", "Categories", "menu:categories")),
		tg.NewInlineKeyboardRow(button("Помощь", "Help", "help:")),
	)
}

func (h *Handler) handleSettingChoice(ctx context.Context, cb *tg.CallbackQuery) {
	if cb.From == nil || cb.Message == nil || cb.Message.Chat == nil {
		return
	}
	id := cb.From.ID
	locale := h.userLocale(ctx, id)
	key, value, _ := strings.Cut(cb.Data, ":")
	if !h.saveSetting(ctx, id, key, value) {
		_, _ = h.bot.Request(tg.NewCallback(cb.ID, tr(locale, "Не удалось сохранить настройку", "Could not save setting")))
		return
	}
	if key == "lang" {
		locale = value
	}
	_, _ = h.bot.Request(tg.NewCallback(cb.ID, tr(locale, "Сохранено", "Saved")))
	if !privateChat(cb.Message.Chat, cb.From) {
		return
	}
	h.showMenuPage(ctx, id, id, cb.Message.MessageID, "settings")
	if key == "lang" {
		// Telegram only replaces a reply keyboard on a new message.
		msg := tg.NewMessage(id, tr(locale, "Язык обновлён", "Language updated"))
		msg.ReplyMarkup = ui.CreateMainMenuKeyboard(locale)
		_, _ = h.bot.Send(msg)
	}
}

func (h *Handler) saveSetting(ctx context.Context, id int64, key, value string) bool {
	if key == "tenant" {
		s, err := h.auth.GetSession(ctx, id)
		if err != nil || s == nil {
			return false
		}
		list, err := h.tenants.ListTenants(ctx, s.AccessToken)
		if err != nil {
			return false
		}
		for _, t := range list {
			if t.ID == value {
				return h.auth.sessionRepo.UpdateTenantID(ctx, id, value) == nil
			}
		}
		return false
	}
	if h.prefs == nil {
		return false
	}
	pref, err := h.prefs.GetPreferences(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		pref = &repository.UserPreferences{TelegramID: id, Language: "ru", DefaultCurrency: "RUB"}
	} else if err != nil || pref == nil {
		return false
	}
	switch key {
	case "lang":
		if value != "ru" && value != "en" {
			return false
		}
		pref.Language = value
	case "cur":
		switch value {
		case "RUB", "USD", "EUR", "GBP", "JPY":
			pref.DefaultCurrency = value
		default:
			return false
		}
	default:
		return false
	}
	return h.prefs.SavePreferences(ctx, pref) == nil
}
