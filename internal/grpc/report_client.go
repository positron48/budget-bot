// Package grpc contains gRPC client facades used by the bot.
package grpc

import (
	"context"
	"sort"
	"time"

	"budget-bot/internal/domain"
	pb "budget-bot/internal/pb/budget/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/metadata"
)

// ReportClient exposes read-only reporting operations.
type ReportClient interface {
	GetStats(ctx context.Context, tenantID string, from, to time.Time, accessToken, locale string) (*domain.Stats, error)
	TopCategories(ctx context.Context, tenantID string, from, to time.Time, limit int, accessToken, locale string) ([]*domain.CategoryTotal, error)
	Recent(ctx context.Context, tenantID string, limit int, accessToken string) ([]string, error)
}

// FakeReportClient is a stubbed implementation for tests and local runs.
type FakeReportClient struct{}

// GetStats returns a fake stats response.
func (f *FakeReportClient) GetStats(_ context.Context, tenantID string, from, to time.Time, _, _ string) (*domain.Stats, error) {
	_ = tenantID
	return &domain.Stats{Period: from.Format("2006-01-02") + ".." + to.Format("2006-01-02"), TotalIncome: 2500000, TotalExpense: 1750000, Currency: "RUB"}, nil
}

// TopCategories returns fake top categories.
func (f *FakeReportClient) TopCategories(_ context.Context, tenantID string, from, to time.Time, limit int, _, _ string) ([]*domain.CategoryTotal, error) {
	_ = tenantID
	_ = from
	_ = to
	_ = limit
	return []*domain.CategoryTotal{{CategoryID: "cat-food", Name: "Питание", SumMinor: 500000, Currency: "RUB"}, {CategoryID: "cat-transport", Name: "Транспорт", SumMinor: 300000, Currency: "RUB"}}, nil
}

// Recent returns fake recent lines.
func (f *FakeReportClient) Recent(_ context.Context, tenantID string, limit int, _ string) ([]string, error) {
	_ = tenantID
	_ = limit
	return []string{"-1000 продукты", "-300 такси", "+50000 зарплата"}, nil
}

// ReportGRPCClient calls remote Report service via gRPC.
type ReportGRPCClient struct {
	client pb.ReportServiceClient
	logger *zap.Logger
}

// NewGRPCReportClient constructs a GRPCReportClient.
func NewGRPCReportClient(c pb.ReportServiceClient, logger *zap.Logger) *ReportGRPCClient {
	return &ReportGRPCClient{client: c, logger: logger}
}

// GetStats uses the same monthly snapshot for totals and the category breakdown.
func (g *ReportGRPCClient) GetStats(ctx context.Context, tenantID string, from, _ time.Time, accessToken, locale string) (*domain.Stats, error) {
	_, offset := from.Zone()
	res, err := g.client.GetMonthlySummary(budgetContext(ctx, tenantID, accessToken), &pb.GetMonthlySummaryRequest{
		Year: int32(from.Year()), Month: int32(from.Month()),
		TimezoneOffsetMinutes: int32(-offset / 60), Locale: locale,
	})
	if err != nil {
		return nil, err
	}
	st := &domain.Stats{
		Period:       from.Format("2006-01"),
		TotalIncome:  res.GetTotalIncome().GetMinorUnits(),
		TotalExpense: res.GetTotalExpense().GetMinorUnits(),
		Currency:     res.GetTotalIncome().GetCurrencyCode(),
	}
	for _, it := range res.GetItems() {
		if it.GetType() != pb.TransactionType_TRANSACTION_TYPE_EXPENSE {
			continue
		}
		total := it.GetTotal()
		st.ExpenseCategories = append(st.ExpenseCategories, &domain.CategoryTotal{
			CategoryID: it.GetCategoryId(), Name: it.GetCategoryName(),
			SumMinor: total.GetMinorUnits(), Currency: total.GetCurrencyCode(),
		})
	}
	items := st.ExpenseCategories
	sort.Slice(items, func(i, j int) bool { return items[i].SumMinor > items[j].SumMinor })
	return st, nil
}

// TopCategories preserves the standalone command with a custom limit.
func (g *ReportGRPCClient) TopCategories(ctx context.Context, tenantID string, from, to time.Time, limit int, accessToken, locale string) ([]*domain.CategoryTotal, error) {
	st, err := g.GetStats(ctx, tenantID, from, to, accessToken, locale)
	if err != nil {
		return nil, err
	}
	items := st.ExpenseCategories
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// Recent returns recent transactions as strings (not implemented by backend).
func (g *ReportGRPCClient) Recent(ctx context.Context, _ string, _ int, accessToken string) ([]string, error) {
	g.logger.Debug("Recent request",
		zap.String("accessToken", accessToken[:10]+"..."))

	// Not defined in proto; return empty for now (token attached for future use)
	if accessToken != "" {
		_ = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+accessToken)
	}
	return []string{}, nil
}
