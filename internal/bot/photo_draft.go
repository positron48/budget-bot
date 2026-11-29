package bot

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"budget-bot/internal/domain"
	"budget-bot/internal/llm"
	"golang.org/x/text/currency"
)

type photoAllocation struct {
	ID, Name string
	Amount   int64
}

type photoDraft struct {
	Merchant, Date, Currency string
	Amount                   int64
	Categories               []photoAllocation
	Groups                   []photoAllocation
	FallbackDate             bool
}

func receiptCurrency(mark string) string {
	token := strings.ToUpper(strings.TrimSpace(mark))
	switch token {
	case "€", "EURO", "EUROS", "ЕВРО":
		return "EUR"
	case "₽", "РУБ", "РУБ.", "РУБЛЕЙ", "РУБЛЯ", "RUR":
		return "RUB"
	case "US$", "US DOLLARS":
		return "USD"
	case "CA$", "C$":
		return "CAD"
	case "AU$", "A$":
		return "AUD"
	case "RM":
		return "MYR"
	}
	if len(token) != 3 || token == "XXX" || token == "XTS" {
		return ""
	}
	unit, err := currency.ParseISO(token)
	if err != nil {
		return ""
	}
	return unit.String()
}

func printedCurrency(marks []string) string {
	var result string
	var ambiguous []string
	for _, mark := range marks {
		code := receiptCurrency(mark)
		if code == "" {
			ambiguous = append(ambiguous, strings.TrimSpace(mark))
			continue
		}
		if result != "" && code != result {
			return ""
		}
		result = code
	}
	for _, mark := range ambiguous {
		switch mark {
		case "$":
			if !strings.Contains("|USD|CAD|AUD|NZD|SGD|HKD|MXN|ARS|CLP|COP|", "|"+result+"|") {
				return ""
			}
		case "¥", "￥":
			if result != "JPY" && result != "CNY" {
				return ""
			}
		case "£":
			if result != "GBP" && result != "EGP" {
				return ""
			}
		default:
			return ""
		}
	}
	return result
}

func readPhotoDraft(r llm.Receipt, cats []*domain.Category, sent time.Time) photoDraft {
	d := photoDraft{Merchant: strings.Join(strings.Fields(r.Merchant), " "), Currency: printedCurrency(r.CurrencyMarks)}
	name := []rune(d.Merchant)
	if len(name) > 120 {
		d.Merchant = string(name[:120])
	}
	date, err := time.Parse(time.DateOnly, r.Date)
	if err != nil {
		date = sent.UTC()
		d.FallbackDate = true
	}
	d.Date = date.Format(time.DateOnly)
	d.Amount, _ = parsePaymentAmount(r.Total)
	for _, c := range cats {
		d.Categories = append(d.Categories, photoAllocation{ID: c.ID, Name: c.Name})
	}
	left := d.Amount
	seen := map[int]bool{}
	for _, g := range r.Groups {
		n, err := parsePaymentAmount(g.Amount)
		if err != nil || g.Category < 1 || g.Category > len(cats) || seen[g.Category] || n > left {
			d.Groups = nil
			return d
		}
		part := d.Categories[g.Category-1]
		part.Amount = n
		d.Groups = append(d.Groups, part)
		left -= n
		seen[g.Category] = true
	}
	if left != 0 {
		d.Groups = nil
	}
	return d
}

var correctionPattern = regexp.MustCompile(`^([0-9]+(?:[.,][0-9]{1,2})?)(?:\s*([^0-9\s]+))?(?:\s+(\d{4}-\d{2}-\d{2}))?$`)

func (d *photoDraft) correct(input string) bool {
	parts := correctionPattern.FindStringSubmatch(strings.TrimSpace(input))
	if parts == nil {
		return false
	}
	amount, err := parsePaymentAmount(parts[1])
	if err != nil {
		return false
	}
	code := d.Currency
	if parts[2] != "" {
		code = receiptCurrency(parts[2])
	}
	if code == "" {
		return false
	}
	if parts[3] != "" {
		day, err := time.Parse(time.DateOnly, parts[3])
		if err != nil {
			return false
		}
		d.Date = day.Format(time.DateOnly)
		d.FallbackDate = false
	}
	if amount != d.Amount {
		if len(d.Groups) == 1 {
			d.Groups[0].Amount = amount
		} else {
			d.Groups = nil
		}
	}
	d.Amount, d.Currency = amount, code
	return true
}

// Adjust one secondary category and assign the remaining amount to the first.
func (d *photoDraft) adjustShare(index int, input string) bool {
	if index < 0 || index >= len(d.Categories) || len(d.Groups) == 0 {
		return false
	}
	part := d.Categories[index]
	if part.ID == d.Groups[0].ID {
		return false
	}
	var amount int64
	if strings.TrimSpace(input) != "0" {
		var err error
		amount, err = parsePaymentAmount(input)
		if err != nil {
			return false
		}
	}
	if amount >= d.Amount {
		return false
	}
	groups := []photoAllocation{d.Groups[0]}
	left := d.Amount - amount
	for _, g := range d.Groups[1:] {
		if g.ID != part.ID {
			if g.Amount >= left {
				return false
			}
			groups = append(groups, g)
			left -= g.Amount
		}
	}
	if amount > 0 {
		part.Amount = amount
		groups = append(groups, part)
	}
	groups[0].Amount = left
	d.Groups = groups
	return true
}

func (d photoDraft) ready() bool {
	if d.Amount <= 0 || d.Currency == "" || len(d.Groups) == 0 {
		return false
	}
	remaining := d.Amount
	for _, g := range d.Groups {
		if g.ID == "" || g.Amount <= 0 || g.Amount > remaining {
			return false
		}
		remaining -= g.Amount
	}
	return remaining == 0
}

func (d photoDraft) preview(locale string) string {
	lines := []string{tr(locale, "Проверьте чек", "Review receipt")}
	if d.Merchant != "" {
		lines = append(lines, d.Merchant)
	}
	date := d.Date
	if d.FallbackDate {
		date += tr(locale, " (дата сообщения)", " (message date)")
	}
	lines = append(lines, date)
	cur := d.Currency
	if cur == "" {
		cur = tr(locale, "· выберите валюту", "· choose currency")
	}
	if d.Amount > 0 {
		lines = append(lines, tr(locale, "Итого · ", "Total · ")+displayPaymentAmount(d.Amount, cur))
	} else {
		lines = append(lines, tr(locale, "Введите итоговую сумму", "Enter the receipt total"))
	}
	for _, g := range d.Groups {
		lines = append(lines, g.Name+" · "+strings.TrimSpace(displayPaymentAmount(g.Amount, d.Currency)))
	}
	if len(d.Groups) == 0 {
		lines = append(lines, tr(locale, "Выберите категорию расхода", "Choose an expense category"))
	}
	return strings.Join(lines, "\n")
}

func photoRef(id, version int64) string { return fmt.Sprintf("rc:%d:%d:", id, version) }
