// Package ui contains helpers to format messages and build keyboards.
package ui

import (
	"fmt"
	"strconv"
	"strings"

	"budget-bot/internal/domain"
)

// MessageFormatter provides helpers to format bot messages.
type MessageFormatter struct{}

// NewMessageFormatter constructs a MessageFormatter.
func NewMessageFormatter() *MessageFormatter { return &MessageFormatter{} }

// Money formats minor units without losing cents at large balances.
func Money(minor int64, currency, locale string) string {
	group, decimal := " ", ","
	if locale == "en" {
		group, decimal = ",", "."
	}
	digits := strings.TrimPrefix(strconv.FormatInt(minor, 10), "-")
	if len(digits) < 3 {
		digits = strings.Repeat("0", 3-len(digits)) + digits
	}
	whole, cents := digits[:len(digits)-2], digits[len(digits)-2:]
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + group + whole[i:]
	}
	if minor < 0 {
		whole = "-" + whole
	}
	return whole + decimal + cents + " " + currency
}

// FormatMoney renders money from minor units with currency code, e.g., 1234 RUB.
func (mf *MessageFormatter) FormatMoney(amountMinor int64, currency string) string {
	return fmt.Sprintf("%.2f %s", float64(amountMinor)/100.0, currency)
}

// FormatStats renders a compact stats summary.
func (mf *MessageFormatter) FormatStats(stats *domain.Stats, locale string) string {
	title, income, expenses, categories := "Статистика", "Доходы", "Расходы", "Основные расходы"
	if locale == "en" {
		title, income, expenses, categories = "Summary", "Income", "Expenses", "Top expenses"
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s · %s\n%s · %s\n%s · %s", title, stats.Period,
		income, Money(stats.TotalIncome, stats.Currency, locale),
		expenses, Money(stats.TotalExpense, stats.Currency, locale))
	if len(stats.ExpenseCategories) > 0 {
		text.WriteString("\n\n" + categories)
		for _, c := range stats.ExpenseCategories[:min(5, len(stats.ExpenseCategories))] {
			fmt.Fprintf(&text, "\n%s · %s", c.Name, Money(c.SumMinor, c.Currency, locale))
		}
	}
	return text.String()
}

// FormatCategoriesList renders a simple categories list.
func (mf *MessageFormatter) FormatCategoriesList(categories []*domain.Category) string {
	if len(categories) == 0 {
		return "Категорий нет"
	}
	result := "Категории:\n"
	for _, c := range categories {
		result += fmt.Sprintf("%s %s\n", c.Emoji, c.Name)
	}
	return result
}

// FormatTransactionLine renders a one-line transaction entry.
func (mf *MessageFormatter) FormatTransactionLine(sign string, amountMinor int64, currency, comment string) string {
	return fmt.Sprintf("%s %.2f %s %s", sign, float64(amountMinor)/100.0, currency, comment)
}
