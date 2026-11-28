package bot

import "testing"

func TestMulticurrencyMessages(t *testing.T) {
	for _, tc := range []struct {
		text, currency string
		minor          int64
	}{
		{"20 евро продукты", "EUR", 2000}, {"20€ продукты", "EUR", 2000}, {"€20 продукты", "EUR", 2000},
		{"$20 такси", "USD", 2000}, {"20 usd такси", "USD", 2000}, {"20USD такси", "USD", 2000},
		{"20 долларов такси", "USD", 2000}, {"1 доллар кофе", "USD", 100}, {"2 доллара кофе", "USD", 200},
		{"12.05 EUR кофе", "EUR", 1205}, {"12,05евро кофе", "EUR", 1205}, {"+12.05$ возврат", "USD", 1205},
		{"100 рублей кофе", "RUB", 10000}, {"100руб. кофе", "RUB", 10000}, {"20 кофе", "", 2000},
		{"20 eurovision", "", 2000}, {"20 недолларов", "", 2000}, {"12.08 20 евро такси", "EUR", 2000},
	} {
		t.Run(tc.text, func(t *testing.T) {
			parsed, err := NewMessageParser().ParseMessage(tc.text)
			if err != nil || !parsed.IsValid || parsed.Currency != tc.currency || parsed.Amount.AmountMinor != tc.minor {
				t.Fatalf("parsed=%+v err=%v", parsed, err)
			}
		})
	}
}
func TestConflictingCurrencies(t *testing.T) {
	for _, text := range []string{"20 EUR USD кофе", "$20 евро кофе", "20 рублей $"} {
		parsed, _ := NewMessageParser().ParseMessage(text)
		if parsed.IsValid || len(parsed.Errors) == 0 {
			t.Fatalf("accepted ambiguous currency: %+v", parsed)
		}
	}
}

func TestDecimalAmountAndNumericDescription(t *testing.T) {
	for _, tc := range []struct {
		input, description string
		minor              int64
		day, month         int
	}{
		{"6.02$ проезд по карте pass10", "проезд по карте pass10", 602, 0, 0},
		{"$6.02 карта10", "карта10", 602, 0, 0},
		{"6.02 USD проезд 10", "проезд 10", 602, 0, 0},
		{"USD 6.02 2 билета", "2 билета", 602, 0, 0},
		{"6.02 проезд 10", "проезд 10", 602, 0, 0},
		{"pass10 10$ проезд", "pass10 проезд", 1000, 0, 0},
		{"28.11 6.02$ сумма10", "сумма10", 602, 28, 11},
		{"6.02$ карта10 28.11", "карта10", 602, 28, 11},
		{"6.02 20.05$ такси", "такси", 2005, 6, 2},
		{"28.11, 6.02 такси", "такси", 602, 28, 11},
		{"28.11 6.02 такси", "такси", 602, 28, 11},
		{"20 евро такси 12.08", "такси", 2000, 12, 8},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := NewMessageParser().ParseMessage(tc.input)
			if err != nil || !got.IsValid || got.Amount.AmountMinor != tc.minor || got.Description != tc.description {
				t.Fatalf("parsed %+v (amount %+v), error %v", got, got.Amount, err)
			}
			if tc.day == 0 {
				if got.OccurredAt != nil {
					t.Fatalf("unexpected date %v", got.OccurredAt)
				}
			} else if got.OccurredAt == nil || got.OccurredAt.Local().Day() != tc.day || int(got.OccurredAt.Local().Month()) != tc.month {
				t.Fatalf("expected %d.%d, got %v", tc.day, tc.month, got.OccurredAt)
			}
		})
	}
}
