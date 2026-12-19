package bot

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"budget-bot/internal/bot/ui"
	pb "budget-bot/internal/pb/budget/v1"
	"github.com/stretchr/testify/require"
)

func TestAssetPageOnlyNonzeroBankBalances(t *testing.T) {
	balance := func(minor int64, currency string) *pb.AssetBalance {
		return &pb.AssetBalance{Amount: &pb.Money{MinorUnits: minor, CurrencyCode: currency}}
	}
	hidden := []*pb.AssetAccount{
		{Kind: "bank", Name: "No balances"},
		{Kind: "bank", Name: "Missing", Balances: []*pb.AssetBalance{nil, {ConfirmedAmount: &pb.Money{MinorUnits: 123, CurrencyCode: "EUR"}}}},
		{Kind: "bank", Name: "Empty", Balances: []*pb.AssetBalance{balance(0, "EUR"), balance(0, "USD")}},
		{Kind: "bank", Name: "Archived", Archived: true, Balances: []*pb.AssetBalance{balance(200, "USD")}},
	}
	for _, kind := range []string{"cash", "deposit", "investment", "property", "other"} {
		hidden = append(hidden, &pb.AssetAccount{Kind: kind, Name: kind, Balances: []*pb.AssetBalance{balance(100000, "RUB")}})
	}
	accounts := append(hidden,
		&pb.AssetAccount{Kind: "bank", Name: "Visa", Institution: "Bank", Balances: []*pb.AssetBalance{balance(123456, "EUR"), balance(0, "USD"), balance(7, "CAD")}},
		&pb.AssetAccount{Kind: "bank", Name: "Overdraft", Balances: []*pb.AssetBalance{balance(-1, "GBP")}},
	)
	text, kb := assetPage(accounts, "en", "scope", 0)
	require.Equal(t, "<b>Bank accounts</b>\n\nVisa (Bank) · 1,234.56 EUR / 0.07 CAD\nOverdraft · -0.01 GBP", text)
	require.Len(t, kb.InlineKeyboard, 1)
	require.Len(t, kb.InlineKeyboard[0], 1)
	require.Equal(t, "Refresh", kb.InlineKeyboard[0][0].Text)

	for _, empty := range [][]*pb.AssetAccount{nil, hidden} {
		text, kb = assetPage(empty, "ru", "scope", 3)
		require.Contains(t, text, "Нет банковских счетов с ненулевым остатком")
		require.Len(t, kb.InlineKeyboard[0], 1)
		require.Equal(t, "Обновить", kb.InlineKeyboard[0][0].Text)
		require.Equal(t, "assets:scope:0", *kb.InlineKeyboard[0][0].CallbackData)
	}
	require.Equal(t, "-92 233 720 368 547 758,08 USD", ui.Money(math.MinInt64, "USD", "ru"))
}

func TestAssetPageNavigation(t *testing.T) {
	var accounts []*pb.AssetAccount
	for i := range 31 {
		accounts = append(accounts, &pb.AssetAccount{Kind: "bank", Name: fmt.Sprintf("Card %02d %s", i, strings.Repeat("&", 80)), Balances: []*pb.AssetBalance{{Amount: &pb.Money{MinorUnits: int64(i + 1), CurrencyCode: "RUB"}}}})
	}
	var all strings.Builder
	var lastPage int
	for i := 0; i < len(accounts); i++ {
		text, kb := assetPage(accounts, "ru", "scope", i)
		require.Less(t, len(text), 4096)
		require.Contains(t, text, "Банковские счета")
		all.WriteString(text)
		nav := kb.InlineKeyboard[len(kb.InlineKeyboard)-1]
		if i > 0 {
			require.Equal(t, fmt.Sprintf("assets:scope:%d", i-1), *nav[0].CallbackData)
		}
		if nav[len(nav)-1].Text != "→" {
			lastPage = i
			break
		}
		require.Equal(t, fmt.Sprintf("assets:scope:%d", i+1), *nav[len(nav)-1].CallbackData)
	}
	require.Positive(t, lastPage)
	for i := range len(accounts) {
		require.Equal(t, 1, strings.Count(all.String(), fmt.Sprintf("Card %02d ", i)))
	}
}
