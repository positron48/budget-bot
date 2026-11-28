// Package bot contains the core Telegram bot business logic.
package bot

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"budget-bot/internal/domain"
)

// MessageParser parses free-form text into structured transactions.
type MessageParser struct{ currency *CurrencyParser }

// ValidationError describes invalid user input.
type ValidationError struct {
	Field   string
	Message string
}

// ParsedTransaction is a result of parsing a message text.
type ParsedTransaction struct {
	Type        domain.TransactionType
	Amount      *domain.Money
	Currency    string
	Description string
	OccurredAt  *time.Time
	IsValid     bool
	Errors      []string
}

// NewMessageParser constructs a MessageParser with default currency parser.
func NewMessageParser() *MessageParser { return &MessageParser{currency: NewCurrencyParser()} }

var (
	amountRe   = regexp.MustCompile(`(?i)([+\-]?\d+[\.,]?\d*)`)
	dateDDMMYY = regexp.MustCompile(`^(\d{1,2})[./](\d{1,2})(?:[./](\d{2,4}))?$`)
)

// ParseMessage converts input text into a ParsedTransaction.
func (p *MessageParser) ParseMessage(text string) (*ParsedTransaction, error) {
	original := strings.TrimSpace(text)
	result := &ParsedTransaction{IsValid: false}
	if original == "" {
		result.Errors = append(result.Errors, "empty message")
		return result, nil
	}

	// Date parsing: today/yesterday/day before yesterday
	lower := strings.ToLower(original)
	now := time.Now()
	if strings.Contains(lower, "сегодня") {
		localTime := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		utcTime := localTime.UTC()
		result.OccurredAt = &utcTime
		lower = strings.ReplaceAll(lower, "сегодня", "")
	} else if strings.Contains(lower, "вчера") {
		localTime := now.AddDate(0, 0, -1)
		localTime = time.Date(localTime.Year(), localTime.Month(), localTime.Day(), 0, 0, 0, 0, localTime.Location())
		utcTime := localTime.UTC()
		result.OccurredAt = &utcTime
		lower = strings.ReplaceAll(lower, "вчера", "")
	} else if strings.Contains(lower, "позавчера") {
		localTime := now.AddDate(0, 0, -2)
		localTime = time.Date(localTime.Year(), localTime.Month(), localTime.Day(), 0, 0, 0, 0, localTime.Location())
		utcTime := localTime.UTC()
		result.OccurredAt = &utcTime
		lower = strings.ReplaceAll(lower, "позавчера", "")
	}

	// Keep currency, dates and amounts tied to their source words. A number
	// inside an identifier (e.g. pass10) is never a second amount.
	words := strings.Fields(lower)
	tokens := make([]transactionWord, len(words))
	for i, word := range words {
		code, _, cleaned := p.currency.ParseCurrency(word)
		if code == "CONFLICT" || (code != "" && result.Currency != "" && code != result.Currency) {
			result.Errors = append(result.Errors, "Укажите одну валюту операции / Specify one transaction currency")
			return result, nil
		}
		if code != "" {
			result.Currency = code
		}
		date := numericDate(word, now)
		tokens[i] = transactionWord{currency: code, date: date}
		words[i] = cleaned
		// Slash dates and dates with an explicit year cannot be decimal amounts.
		if date == nil || (!strings.Contains(word, "/") && strings.Count(word, ".") == 1) {
			tokens[i].amount = standaloneAmount(cleaned)
		}
	}
	if i := amountWord(tokens, result.OccurredAt == nil); i >= 0 {
		loc := tokens[i].amount
		token := words[i][loc[0]:loc[1]]
		words[i] = strings.TrimSpace(words[i][:loc[0]] + words[i][loc[1]:])
		if result.OccurredAt == nil {
			for j, word := range tokens {
				if j != i && word.date != nil {
					result.OccurredAt = word.date
					words[j] = ""
					break
				}
			}
		}
		numeric := strings.ReplaceAll(token, ",", ".")
		numericAbs := strings.TrimLeft(numeric, "+-")
		if strings.Contains(numericAbs, ".") {
			parts := strings.SplitN(numericAbs, ".", 2)
			wholeAbs, _ := strconv.ParseInt(parts[0], 10, 64)
			frac := parts[1]
			if len(frac) == 1 {
				frac = frac + "0"
			}
			if len(frac) > 2 {
				frac = frac[:2]
			}
			minorAbs, _ := strconv.ParseInt(frac, 10, 64)
			amountMinor := (wholeAbs * 100) + minorAbs
			result.Amount = domain.NewMoney(amountMinor, result.Currency)
		} else {
			wholeAbs, _ := strconv.ParseInt(numericAbs, 10, 64)
			result.Amount = domain.NewMoney(wholeAbs*100, result.Currency)
		}

		// Determine type by sign; default to expense
		result.Type = domain.TransactionExpense
		if strings.HasPrefix(token, "+") {
			result.Type = domain.TransactionIncome
		}
	}

	// Remaining text as description
	result.Description = strings.Join(slices.DeleteFunc(words, func(word string) bool { return word == "" }), " ")

	// Validate
	verrs := p.Validate(result)
	if len(verrs) > 0 {
		for _, e := range verrs {
			result.Errors = append(result.Errors, e.Field+": "+e.Message)
		}
		result.IsValid = false
	} else {
		result.IsValid = true
	}
	return result, nil
}

type transactionWord struct {
	amount   []int
	currency string
	date     *time.Time
}

func numericDate(word string, now time.Time) *time.Time {
	m := dateDDMMYY.FindStringSubmatch(strings.Trim(word, "(),;:!?[]"))
	if m == nil {
		return nil
	}
	day, _ := strconv.Atoi(m[1])
	month, _ := strconv.Atoi(m[2])
	year := now.Year()
	if m[3] != "" {
		year, _ = strconv.Atoi(m[3])
		if year < 100 {
			year += 2000
		}
	}
	date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, now.Location())
	if date.Day() != day || int(date.Month()) != month {
		return nil
	}
	utc := date.UTC()
	return &utc
}

func standaloneAmount(word string) []int {
	for _, loc := range amountRe.FindAllStringIndex(word, -1) {
		before, _ := utf8.DecodeLastRuneInString(word[:loc[0]])
		after, _ := utf8.DecodeRuneInString(word[loc[1]:])
		if unicode.IsLetter(before) || unicode.IsLetter(after) || before == '_' || after == '_' {
			continue
		}
		return loc
	}
	return nil
}

// Prefer currency attached to the number, then a separate currency word.
// With no currency marker, "12.08 100 кофе" follows the date-first syntax.
func amountWord(tokens []transactionWord, allowDate bool) int {
	first, adjacent := -1, -1
	for i, t := range tokens {
		if t.amount == nil {
			continue
		}
		if t.currency != "" {
			return i
		}
		if first < 0 {
			first = i
		}
		if adjacent < 0 && ((i > 0 && tokens[i-1].currency != "" && tokens[i-1].amount == nil) ||
			(i+1 < len(tokens) && tokens[i+1].currency != "" && tokens[i+1].amount == nil)) {
			adjacent = i
		}
	}
	if adjacent >= 0 {
		return adjacent
	}
	if first >= 0 && allowDate && tokens[first].date != nil && first+1 < len(tokens) && tokens[first+1].amount != nil {
		return first + 1
	}
	return first
}

// Validate performs basic validation of the parsed transaction.
func (p *MessageParser) Validate(parsed *ParsedTransaction) []ValidationError {
	var errs []ValidationError
	if parsed == nil {
		return []ValidationError{{Field: "_", Message: "nil parsed transaction"}}
	}
	if parsed.Amount == nil || parsed.Amount.AmountMinor == 0 {
		errs = append(errs, ValidationError{Field: "amount", Message: "not found"})
	}
	if parsed.Currency != "" && !p.currency.ValidateCurrency(parsed.Currency) {
		errs = append(errs, ValidationError{Field: "currency", Message: "invalid"})
	}
	return errs
}
