package ui

import tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"

type menuItem struct {
	command, ru, en string
}

func (item menuItem) label(locale string) string {
	if locale == "en" {
		return item.en
	}
	return item.ru
}

var menuRows = [][]menuItem{
	{{"assets", "💰 Накопления", "💰 Assets"}, {"recent", "🧾 Операции", "🧾 Recent"}},
	{{"payments", "📅 Платежи", "📅 Payments"}, {"stats", "📊 За месяц", "📊 This month"}},
	{{"settings", "⚙️ Настройки", "⚙️ Settings"}},
}

// MainMenuCommand also accepts a keyboard that was sent before a language change.
func MainMenuCommand(text string) string {
	for _, row := range menuRows {
		for _, item := range row {
			if text == item.ru || text == item.en {
				return item.command
			}
		}
	}
	return ""
}

func CreateMainMenuKeyboard(locale string) tg.ReplyKeyboardMarkup {
	var rows [][]tg.KeyboardButton
	for _, items := range menuRows {
		var row []tg.KeyboardButton
		for _, item := range items {
			row = append(row, tg.NewKeyboardButton(item.label(locale)))
		}
		rows = append(rows, row)
	}
	kb := tg.NewReplyKeyboard(rows...)
	kb.ResizeKeyboard = true
	kb.InputFieldPlaceholder = "250 кофе"
	if locale == "en" {
		kb.InputFieldPlaceholder = "250 coffee"
	}
	return kb
}

// PrivateCommands updates the native Telegram menu, including chats with an old reply keyboard.
func PrivateCommands(locale string) tg.SetMyCommandsConfig {
	var commands []tg.BotCommand
	for _, item := range []menuItem{
		{"assets", "Остатки на банковских счетах", "Bank account balances"},
		{"recent", "Последние операции", "Recent transactions"},
		{"payments", "Платежи на сегодня", "Payments due today"},
		{"stats", "Доходы и расходы за месяц", "Monthly income and expenses"},
		{"settings", "Настройки бота и счетов", "Bot and account settings"},
		{"help", "Как пользоваться ботом", "How to use the bot"},
		{"menu", "Показать клавиатуру", "Show the keyboard"},
	} {
		commands = append(commands, tg.BotCommand{Command: item.command, Description: item.label(locale)})
	}
	return tg.NewSetMyCommandsWithScopeAndLanguage(tg.NewBotCommandScopeAllPrivateChats(), locale, commands...)
}

func CreateHelpKeyboard(locale string) tg.InlineKeyboardMarkup {
	var rows [][]tg.InlineKeyboardButton
	for _, items := range [][]menuItem{
		{{"transactions", "Операции и чеки", "Entries and receipts"}, {"assets", "Накопления", "Assets"}},
		{{"payments", "Платежи", "Payments"}, {"stats", "Отчёты", "Reports"}},
		{{"categories", "Категории", "Categories"}, {"settings", "Вход и настройки", "Login and settings"}},
	} {
		var row []tg.InlineKeyboardButton
		for _, item := range items {
			row = append(row, tg.NewInlineKeyboardButtonData(item.label(locale), "help:"+item.command))
		}
		rows = append(rows, row)
	}
	return tg.NewInlineKeyboardMarkup(rows...)
}
