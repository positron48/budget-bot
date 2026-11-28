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
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeTxServer struct {
	pb.UnimplementedTransactionServiceServer
	sawAuth, tenant string
	useDefault      bool
	updated         *pb.UpdateTransactionRequest
}

func (s *fakeTxServer) CreateTransaction(ctx context.Context, req *pb.CreateTransactionRequest) (*pb.CreateTransactionResponse, error) {
	s.useDefault = req.UseDefaultAssetAccount
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if tenant := md.Get("x-tenant-id"); len(tenant) > 0 {
			s.tenant = tenant[0]
		}
		vals := md.Get("authorization")
		if len(vals) > 0 {
			s.sawAuth = vals[0]
		}
	}
	return &pb.CreateTransactionResponse{Transaction: &pb.Transaction{Id: "tx1"}}, nil
}

func (s *fakeTxServer) UpdateTransaction(_ context.Context, req *pb.UpdateTransactionRequest) (*pb.UpdateTransactionResponse, error) {
	s.updated = req
	return &pb.UpdateTransactionResponse{Transaction: req.Transaction}, nil
}

func (s *fakeTxServer) ListTransactions(_ context.Context, _ *pb.ListTransactionsRequest) (*pb.ListTransactionsResponse, error) {
	return &pb.ListTransactionsResponse{Transactions: []*pb.Transaction{
		{Type: pb.TransactionType_TRANSACTION_TYPE_EXPENSE, Amount: &pb.Money{CurrencyCode: "RUB", MinorUnits: 10000}, Comment: "такси", OccurredAt: timestamppb.New(time.Now())},
	}}, nil
}

func startTxServer(t *testing.T) (*grpc.Server, string, *fakeTxServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	impl := &fakeTxServer{}
	pb.RegisterTransactionServiceServer(s, impl)
	go func() { _ = s.Serve(lis) }()
	return s, lis.Addr().String(), impl
}

func TestGRPCTransactionClient_CreateAndList(t *testing.T) {
	srv, addr, impl := startTxServer(t)
	defer srv.Stop()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	c := NewGRPCTransactionClient(pb.NewTransactionServiceClient(conn), zap.NewNop())
	// Create
	_, err = c.CreateTransaction(context.Background(), &CreateTransactionRequest{TenantID: "selected", Description: "такси", AmountMinor: 10000, Currency: "RUB", CategoryID: "cat", Type: "expense", OccurredAt: time.Now()}, "tok")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if impl.sawAuth != "Bearer tok" {
		t.Fatalf("auth metadata not set: %q", impl.sawAuth)
	}
	if !impl.useDefault || impl.tenant != "selected" {
		t.Fatalf("default or active tenant missing")
	}
	for _, id := range []string{"account", ""} {
		if _, err = c.UpdateTransactionAccount(context.Background(), "selected", "tx1", id, "tok"); err != nil {
			t.Fatal(err)
		}
		if impl.updated.GetId() != "tx1" || impl.updated.GetTransaction().GetAssetAccountId() != id || len(impl.updated.GetUpdateMask().GetPaths()) != 1 || impl.updated.GetUpdateMask().GetPaths()[0] != "asset_account_id" {
			t.Fatalf("incorrect account-only patch: %v", impl.updated)
		}
	}
	// ListRecent
	got, err := c.ListRecent(context.Background(), "tenant", 1, "tok")
	if err != nil || len(got) != 1 {
		t.Fatalf("list: %v, n=%d", err, len(got))
	}
}
