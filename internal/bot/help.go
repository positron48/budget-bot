package bot

import (
	"budget-bot/internal/bot/ui"
	tg "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func helpPage(locale, topic string) (string, tg.InlineKeyboardMarkup) {
	var text string
	switch topic {
	case "transactions", "транзакции":
		text = tr(locale, `Операции и чеки

250 кофе — расход
+50000 зарплата — доход
вчера 6,02 € продукты — расход с датой и валютой
15.12 800 такси — расход за 15 декабря

Если бот не определил категорию, выберите её под сообщением. После сохранения можно исправить сумму, сменить категорию или счёт и разделить расход.

Фото чека отправляйте в личный чат. Для распознавания бот передаёт фото в OpenRouter. Проверьте сумму, валюту и категории и нажмите «Сохранить».

/recent — последние операции и исправление суммы`,
			`Entries and receipts

250 coffee — expense
+50000 salary — income
15.12 6.02 € groceries — expense with date and currency

Choose a category if prompted. Once saved, you can edit the amount, change the category or account, or split an expense.

Send receipt photos in a private chat. The bot sends the photo to OpenRouter for processing. Review the amount, currency and categories before tapping Save.

/recent — recent transactions and amount corrections`)
	case "assets", "накопления":
		text = tr(locale, `Накопления

/assets — текущие остатки на банковских счетах в личном чате. Каждая сумма показана в валюте счёта. Нулевые остатки скрыты.

Нажмите «Обновить» для повторной сверки. Изменить остаток можно в веб-версии.

/accounts — выбор счёта для новых операций`,
			`Assets

/assets — current bank balances in a private chat. Each amount is shown in its original currency. Zero balances are hidden.

Tap Refresh to check again. Update balances in the web app.

/accounts — default accounts for new entries`)
	case "payments", "платежи":
		text = tr(locale, `Платежи

/payments — что осталось оплатить сегодня. «Оплачено» создаёт расход. Если вы его уже записали, выберите «Привязать расход».

/payments on 9 — напоминать в день платежа с 09:00 по его часовому поясу. Можно указать час от 0 до 23.
/payments off — отключить напоминания`,
			`Payments

/payments — unpaid items due today. Mark paid creates an expense. If already recorded, choose Link expense.

/payments on 9 — reminders from 09:00 on the due date in the payment’s time zone. Choose an hour from 0 to 23.
/payments off — disable reminders`)
	case "stats", "статистика":
		text = tr(locale, `Отчёты

/stats — доходы, расходы и основные категории за месяц
/stats 2026-03 — за март 2026 года
/top_categories 2026-03 10 — десять крупнейших категорий расходов за март
/recent 20 — последние 20 операций
/export — выгрузка операций за месяц в CSV`,
			`Reports

/stats — income, expenses and top categories this month
/stats 2026-03 — March 2026
/top_categories 2026-03 10 — ten largest expense categories in March
/recent 20 — last 20 transactions
/export — export this month’s transactions as CSV`)
	case "categories", "категории", "admin", "админ":
		text = tr(locale, `Категории

/categories — список категорий расходов
/map кофе = Питание — запомнить категорию
/map кофе — проверить правило
/map --all — все правила
/unmap кофе — удалить правило

/create_category код название
/rename_category ID новое название
/delete_category ID`,
			`Categories

/categories — expense categories
/map coffee = Food — remember a category
/map coffee — look up a rule
/map --all — all rules
/unmap coffee — delete a rule

/create_category code name
/rename_category ID new name
/delete_category ID`)
	case "settings", "настройки", "auth", "аутентификация":
		text = tr(locale, `Вход и настройки

Зарегистрируйтесь в веб-версии и войдите в бот через /login.

/settings — настройки
/accounts — счета по умолчанию для каждой валюты
/currency — валюта ввода
/language — язык бота
/switch_tenant — сменить бюджет
/profile — данные профиля
/logout — выйти`,
			`Login and settings

Register in the web app, then sign in with /login.

/settings — settings
/accounts — default accounts by currency
/currency — entry currency
/language — bot language
/switch_tenant — switch budget
/profile — profile details
/logout — sign out`)
	default:
		return tr(locale,
			"Отправьте сумму с описанием, например «250 кофе», или фото чека.\n\n/menu — показать клавиатуру\n/login — войти\n/cancel — отменить ввод",
			"Send an amount and description, e.g. “250 coffee”, or a receipt photo.\n\n/menu — show keyboard\n/login — sign in\n/cancel — cancel input"), ui.CreateHelpKeyboard(locale)
	}
	return text, ui.CreateBackToHelpKeyboard(locale)
}
