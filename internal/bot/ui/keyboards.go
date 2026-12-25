// Package ui contains helpers to build Telegram reply/inline keyboards.
package ui

import (
	"budget-bot/internal/domain"
	grpcclient "budget-bot/internal/grpc"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// CreateCategoryKeyboard builds an inline keyboard for categories.
func CreateCategoryKeyboard(categories []*domain.Category) tgbotapi.InlineKeyboardMarkup {
	var rows [][]tgbotapi.InlineKeyboardButton
	for _, c := range categories {
		btn := tgbotapi.NewInlineKeyboardButtonData(c.Emoji+" "+c.Name, "v1:cat_select:"+c.ID)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(btn))
	}
	return tgbotapi.NewInlineKeyboardMarkup(rows...)
}

// CreatePostSelectionKeyboard builds actions after category is selected.
func CreatePostSelectionKeyboard(source, opID, locale string, expense, showAccount bool) tgbotapi.InlineKeyboardMarkup {
	changeLabel := "Сменить категорию"
	forgetLabel := "Забыть выбор"
	rememberLabel := "Запомнить выбор"
	if locale == "en" {
		changeLabel = "Change category"
		forgetLabel = "Forget choice"
		rememberLabel = "Remember choice"
	}
	accountLabel := "Сменить счёт"
	if locale == "en" {
		accountLabel = "Change account"
	}
	var account []tgbotapi.InlineKeyboardButton
	if showAccount {
		account = append(account, tgbotapi.NewInlineKeyboardButtonData(accountLabel, "acct:edit:"+opID))
	}
	if expense {
		label := "Разделить"
		if locale == "en" {
			label = "Split"
		}
		account = append(account, tgbotapi.NewInlineKeyboardButtonData(label, "sp:open:"+ShortID(opID)))
	}
	edit := "Исправить"
	if locale == "en" {
		edit = "Edit amount"
	}
	editRow := tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(edit, "edit:op:"+opID))
	change := tgbotapi.NewInlineKeyboardButtonData(changeLabel, "v1:change:"+opID)
	action := tgbotapi.NewInlineKeyboardButtonData(rememberLabel, "v1:remember:"+opID)
	if source == "mapping" {
		action = tgbotapi.NewInlineKeyboardButtonData(forgetLabel, "v1:forget:"+opID)
	}
	rows := [][]tgbotapi.InlineKeyboardButton{tgbotapi.NewInlineKeyboardRow(action, change)}
	if len(account) > 0 {
		rows = append(rows, account)
	}
	return tgbotapi.NewInlineKeyboardMarkup(append(rows, editRow)...)
}

// CreateChangeCategoryKeyboard builds category keyboard bound to operation id.
func CreateChangeCategoryKeyboard(categories []*domain.Category, opID string) tgbotapi.InlineKeyboardMarkup {
	op := ShortID(opID)
	var rows [][]tgbotapi.InlineKeyboardButton
	for _, c := range categories {
		data := "v1:cat_select:" + c.ID
		if id := ShortID(c.ID); op != "" && id != "" {
			data = "v2:cat:" + op + ":" + id
		}
		btn := tgbotapi.NewInlineKeyboardButtonData(c.Emoji+" "+c.Name, data)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(btn))
	}
	return tgbotapi.NewInlineKeyboardMarkup(rows...)
}

// CreateLanguageKeyboard builds language selection keyboard.
func CreateLanguageKeyboard() tgbotapi.InlineKeyboardMarkup {
	ru := tgbotapi.NewInlineKeyboardButtonData("🇷🇺 Русский", "lang:ru")
	en := tgbotapi.NewInlineKeyboardButtonData("🇺🇸 English", "lang:en")
	return tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(ru, en))
}

// CreateCurrencyKeyboard builds default currency selection keyboard.
func CreateCurrencyKeyboard() tgbotapi.InlineKeyboardMarkup {
	rub := tgbotapi.NewInlineKeyboardButtonData("₽ RUB", "cur:RUB")
	usd := tgbotapi.NewInlineKeyboardButtonData("$ USD", "cur:USD")
	eur := tgbotapi.NewInlineKeyboardButtonData("€ EUR", "cur:EUR")
	gbp := tgbotapi.NewInlineKeyboardButtonData("£ GBP", "cur:GBP")
	jpy := tgbotapi.NewInlineKeyboardButtonData("¥ JPY", "cur:JPY")
	return tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(rub, usd, eur),
		tgbotapi.NewInlineKeyboardRow(gbp, jpy),
	)
}

// CreateTenantKeyboard builds a tenant selection keyboard.
func CreateTenantKeyboard(items []*grpcclient.Tenant) tgbotapi.InlineKeyboardMarkup {
	var rows [][]tgbotapi.InlineKeyboardButton
	for _, t := range items {
		btn := tgbotapi.NewInlineKeyboardButtonData(t.Name, "tenant:"+t.ID)
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(btn))
	}
	return tgbotapi.NewInlineKeyboardMarkup(rows...)
}

// CreateBackToHelpKeyboard builds a keyboard with back button.
func CreateBackToHelpKeyboard(locale string) tgbotapi.InlineKeyboardMarkup {
	label := "🔙 Назад к справке"
	if locale == "en" {
		label = "🔙 Back to help"
	}
	back := tgbotapi.NewInlineKeyboardButtonData(label, "help:")

	return tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(back),
	)
}
