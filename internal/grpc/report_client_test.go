package grpc

import (
	"context"
	"net"
	"testing"
	"time"

	pb "budget-bot/internal/pb/budget/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type fakeReportServer struct {
	pb.UnimplementedReportServiceServer
	sawAuth, sawTenant string
	calls              int
	lastRequest        *pb.GetMonthlySummaryRequest
}

func (s *fakeReportServer) GetMonthlySummary(ctx context.Context, req *pb.GetMonthlySummaryRequest) (*pb.GetMonthlySummaryResponse, error) {
	s.lastRequest = req
	s.calls++
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if tenants := md.Get("x-tenant-id"); len(tenants) == 1 {
			s.sawTenant = tenants[0]
		}
		vals := md.Get("authorization")
		if len(vals) > 0 {
			s.sawAuth = vals[0]
		}
	}
	return &pb.GetMonthlySummaryResponse{
		Items: []*pb.MonthlyCategorySummaryItem{
			{CategoryId: "c1", CategoryName: "Питание", Type: pb.TransactionType_TRANSACTION_TYPE_EXPENSE, Total: &pb.Money{CurrencyCode: "RUB", MinorUnits: 12000}},
			{CategoryId: "c2", CategoryName: "Доход", Type: pb.TransactionType_TRANSACTION_TYPE_INCOME, Total: &pb.Money{CurrencyCode: "RUB", MinorUnits: 80000}},
			{CategoryId: "c3", CategoryName: "Дом", Type: pb.TransactionType_TRANSACTION_TYPE_EXPENSE, Total: &pb.Money{CurrencyCode: "RUB", MinorUnits: 34000}},
		},
		TotalIncome:  &pb.Money{CurrencyCode: "RUB", MinorUnits: 80000},
		TotalExpense: &pb.Money{CurrencyCode: "RUB", MinorUnits: 46000},
	}, nil
}

func startReportServer(t *testing.T) (*grpc.Server, string, *fakeReportServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	impl := &fakeReportServer{}
	pb.RegisterReportServiceServer(s, impl)
	go func() { _ = s.Serve(lis) }()
	return s, lis.Addr().String(), impl
}

func TestGRPCReportClient_GetStatsAndTop(t *testing.T) {
	srv, addr, impl := startReportServer(t)
	defer srv.Stop()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	c := NewGRPCReportClient(pb.NewReportServiceClient(conn), zap.NewNop())
	ctx := context.Background()
	from := time.Date(2025, 8, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, -1)
	st, err := c.GetStats(ctx, "tenant", from, to, "tok", "ru")
	if err != nil || st.TotalExpense == 0 {
		t.Fatalf("get stats: %v %+v", err, st)
	}
	if impl.sawTenant != "tenant" || impl.lastRequest.Locale != "ru" || impl.calls != 1 {
		t.Fatalf("report scope: %s %s calls=%d", impl.sawTenant, impl.lastRequest.Locale, impl.calls)
	}
	if len(st.ExpenseCategories) != 2 || st.ExpenseCategories[0].CategoryID != "c3" {
		t.Fatalf("monthly expenses: %+v", st.ExpenseCategories)
	}
	top, err := c.TopCategories(ctx, "other", from, to, 1, "tok", "en")
	if err != nil || len(top) != 1 || top[0].CategoryID != "c3" || impl.sawTenant != "other" || impl.lastRequest.Locale != "en" {
		t.Fatalf("top: %v n=%d", err, len(top))
	}
	if impl.sawAuth != "Bearer tok" {
		t.Fatalf("auth metadata not set: %q", impl.sawAuth)
	}
}
