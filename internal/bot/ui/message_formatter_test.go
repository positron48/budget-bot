package ui

import (
	"strings"
	"testing"

	"budget-bot/internal/domain"
)

func TestMessageFormatter_Formatters(t *testing.T) {
	mf := NewMessageFormatter()
	if mf.FormatMoney(12345, "RUB") != "123.45 RUB" {
		t.Fatalf("money format")
	}
	st := &domain.Stats{Period: "2025-01", TotalIncome: 10000, TotalExpense: 5000, Currency: "USD"}
	text := mf.FormatStats(st, "ru")
	if text == "" || !strings.Contains(text, "Статистика · 2025-01") {
		t.Fatalf("stats format: %s", text)
	}
	cats := []*domain.Category{{ID: "1", Name: "Food", Emoji: "🍽️"}}
	list := mf.FormatCategoriesList(cats)
	if list == "" {
		t.Fatalf("categories format empty")
	}
	if !strings.Contains(list, "Food") {
		t.Fatalf("categories format should contain name: %s", list)
	}
	line := mf.FormatTransactionLine("-", 100, "USD", "coffee")
	if line == "" {
		t.Fatalf("line format empty")
	}
}

func TestMonthlyStatsShowsOnlyFiveLargestExpenses(t *testing.T) {
	stats := &domain.Stats{Period: "2026-03", TotalIncome: 300000, TotalExpense: 132366, Currency: "EUR"}
	for i, name := range []string{"Rent", "Food", "Transport", "Books", "Phone", "Other"} {
		stats.ExpenseCategories = append(stats.ExpenseCategories, &domain.CategoryTotal{Name: name, SumMinor: int64(900 - i), Currency: "EUR"})
	}
	text := NewMessageFormatter().FormatStats(stats, "en")
	for _, line := range []string{"Summary · 2026-03", "Income · 3,000.00 EUR", "Expenses · 1,323.66 EUR", "Rent · 9.00 EUR", "Phone · 8.96 EUR"} {
		if !strings.Contains(text, line) {
			t.Fatalf("missing %q in %s", line, text)
		}
	}
	if strings.Contains(text, "Other") {
		t.Fatal("gave more than five categories")
	}
}
