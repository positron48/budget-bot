package grpc

import (
	"context"
	"fmt"
	"math"
	"time"

	pb "budget-bot/internal/pb/budget/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CreateTransactionRequest is an app-level request to create a transaction.
type CreateTransactionRequest struct {
	TenantID    string
	Type        string
	AmountMinor int64
	Currency    string
	Description string
	CategoryID  string
	OccurredAt  time.Time
	RequestKey  string
}

// TransactionClient exposes transaction operations.
type TransactionClient interface {
	UpdateTransactionAmount(ctx context.Context, tenant, token string, req *pb.UpdateTransactionRequest) (*pb.Transaction, error)
	SetSplit(ctx context.Context, tenant, token string, req *pb.SetTransactionSplitRequest) (*pb.Transaction, error)
	CreateTransaction(ctx context.Context, req *CreateTransactionRequest, accessToken string) (*pb.Transaction, error)
	UpdateTransactionCategory(ctx context.Context, tenant, txID, categoryID, accessToken string) (*pb.Transaction, error)
	UpdateTransactionAccount(ctx context.Context, tenant, txID, accountID, accessToken string) (*pb.Transaction, error)
	GetTransaction(ctx context.Context, tenant, txID, accessToken string) (*pb.Transaction, error)
	ListRecent(ctx context.Context, tenantID string, limit int, accessToken string) ([]*pb.Transaction, error)
	ListForExport(ctx context.Context, tenantID string, from, to time.Time, limit int, accessToken string) ([]*pb.Transaction, error)
}

// FakeTransactionClient is a temporary stub.
// FakeTransactionClient is a stubbed client for tests/local runs.
type FakeTransactionClient struct{}

// CreateTransaction returns a fake transaction id.
func (f *FakeTransactionClient) CreateTransaction(_ context.Context, req *CreateTransactionRequest, _ string) (*pb.Transaction, error) {
	if req.Description == "FAIL" {
		return nil, fmt.Errorf("forced failure")
	}
	return &pb.Transaction{Id: "tx-" + req.Description, Amount: &pb.Money{MinorUnits: req.AmountMinor, CurrencyCode: req.Currency}, CategoryId: req.CategoryID}, nil
}

func (f *FakeTransactionClient) UpdateTransactionCategory(_ context.Context, _, id, category, _ string) (*pb.Transaction, error) {
	return &pb.Transaction{Id: id, CategoryId: category}, nil
}
func (f *FakeTransactionClient) UpdateTransactionAccount(_ context.Context, _, id, account, _ string) (*pb.Transaction, error) {
	return &pb.Transaction{Id: id, AssetAccountId: account}, nil
}
func (f *FakeTransactionClient) GetTransaction(_ context.Context, tenant, id, _ string) (*pb.Transaction, error) {
	return &pb.Transaction{Id: id, TenantId: tenant}, nil
}

func (f *FakeTransactionClient) UpdateTransactionAmount(_ context.Context, _, _ string, _ *pb.UpdateTransactionRequest) (*pb.Transaction, error) {
	return nil, fmt.Errorf("editing requires a connected budget")
}

func (g *TransactionGRPCClient) UpdateTransactionAmount(ctx context.Context, tenant, token string, req *pb.UpdateTransactionRequest) (*pb.Transaction, error) {
	res, err := g.client.UpdateTransaction(budgetContext(ctx, tenant, token), req)
	return res.GetTransaction(), err
}

// ListRecent returns an empty list in the fake client.
func (f *FakeTransactionClient) ListRecent(_ context.Context, _ string, _ int, _ string) ([]*pb.Transaction, error) {
	return []*pb.Transaction{}, nil
}

// ListForExport returns an empty list in the fake client.
func (f *FakeTransactionClient) ListForExport(_ context.Context, _ string, _, _ time.Time, _ int, _ string) ([]*pb.Transaction, error) {
	return []*pb.Transaction{}, nil
}

// TransactionGRPCClient calls Transaction service via gRPC.
type TransactionGRPCClient struct {
	client pb.TransactionServiceClient
	logger *zap.Logger
}

// NewGRPCTransactionClient constructs a TransactionGRPCClient.
func NewGRPCTransactionClient(c pb.TransactionServiceClient, logger *zap.Logger) *TransactionGRPCClient {
	return &TransactionGRPCClient{client: c, logger: logger}
}

// CreateTransaction creates a transaction and returns its id.
func (g *TransactionGRPCClient) CreateTransaction(ctx context.Context, req *CreateTransactionRequest, accessToken string) (*pb.Transaction, error) {
	g.logger.Debug("CreateTransaction request",
		zap.String("tenantID", req.TenantID),
		zap.String("type", req.Type),
		zap.Int64("amountMinor", req.AmountMinor),
		zap.String("currency", req.Currency),
		zap.String("description", req.Description),
		zap.String("categoryID", req.CategoryID),
		zap.Time("occurredAt", req.OccurredAt),
		zap.String("accessToken", accessToken[:int(math.Min(float64(len(accessToken)), 10))]+"..."))

	ctx = budgetContext(ctx, req.TenantID, accessToken)
	pbReq := &pb.CreateTransactionRequest{
		UseDefaultAssetAccount: true,
		RequestKey:             req.RequestKey,
		Type:                   mapType(req.Type),
		CategoryId:             req.CategoryID,
		Amount:                 &pb.Money{CurrencyCode: req.Currency, MinorUnits: req.AmountMinor},
		OccurredAt:             timestamppb.New(req.OccurredAt),
		Comment:                req.Description,
	}

	g.logger.Debug("CreateTransaction gRPC request",
		zap.String("type", pbReq.Type.String()),
		zap.String("categoryId", pbReq.CategoryId),
		zap.String("currency", pbReq.Amount.CurrencyCode),
		zap.Int64("amountMinor", pbReq.Amount.MinorUnits),
		zap.String("comment", pbReq.Comment))

	res, err := g.client.CreateTransaction(ctx, pbReq)
	if err != nil {
		g.logger.Error("CreateTransaction gRPC call failed", zap.Error(err))
		return nil, err
	}

	g.logger.Debug("CreateTransaction gRPC response",
		zap.String("transactionId", res.Transaction.Id))

	return res.Transaction, nil
}

// UpdateTransactionCategory updates only category for an existing transaction.
func (g *TransactionGRPCClient) UpdateTransactionCategory(ctx context.Context, tenant, txID, categoryID, accessToken string) (*pb.Transaction, error) {
	return g.updateField(ctx, tenant, txID, accessToken, "category_id", &pb.Transaction{CategoryId: categoryID})
}

func (g *TransactionGRPCClient) UpdateTransactionAccount(ctx context.Context, tenant, txID, accountID, accessToken string) (*pb.Transaction, error) {
	return g.updateField(ctx, tenant, txID, accessToken, "asset_account_id", &pb.Transaction{AssetAccountId: accountID})
}

func (g *TransactionGRPCClient) updateField(ctx context.Context, tenant, id, token, path string, patch *pb.Transaction) (*pb.Transaction, error) {
	res, err := g.client.UpdateTransaction(budgetContext(ctx, tenant, token), &pb.UpdateTransactionRequest{
		Id: id, Transaction: patch, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}},
	})
	return res.GetTransaction(), err
}

func (g *TransactionGRPCClient) GetTransaction(ctx context.Context, tenant, id, token string) (*pb.Transaction, error) {
	res, err := g.client.GetTransaction(budgetContext(ctx, tenant, token), &pb.GetTransactionRequest{Id: id})
	return res.GetTransaction(), err
}

// ListRecent returns recent transactions.
func (g *TransactionGRPCClient) ListRecent(ctx context.Context, tenantID string, limit int, accessToken string) ([]*pb.Transaction, error) {
	g.logger.Debug("ListRecent request",
		zap.String("tenantID", tenantID),
		zap.Int("limit", limit),
		zap.String("accessToken", accessToken[:int(math.Min(float64(len(accessToken)), 10))]+"..."))

	ctx = budgetContext(ctx, tenantID, accessToken)
	if limit <= 0 {
		limit = 10
	}

	req := &pb.ListTransactionsRequest{
		Page: &pb.PageRequest{Page: 1, PageSize: int32(limit), Sort: "occurred_at desc"},
	}

	g.logger.Debug("ListRecent gRPC request",
		zap.Int32("page", req.Page.Page),
		zap.Int32("pageSize", req.Page.PageSize),
		zap.String("sort", req.Page.Sort))

	res, err := g.client.ListTransactions(ctx, req)
	if err != nil {
		g.logger.Error("ListRecent gRPC call failed", zap.Error(err))
		return nil, err
	}

	transactions := res.GetTransactions()
	g.logger.Debug("ListRecent gRPC response",
		zap.Int("transactionsCount", len(transactions)))

	return transactions, nil
}

// ListForExport returns transactions for a period.
func (g *TransactionGRPCClient) ListForExport(ctx context.Context, tenantID string, from, to time.Time, limit int, accessToken string) ([]*pb.Transaction, error) {
	g.logger.Debug("ListForExport request",
		zap.String("tenantID", tenantID),
		zap.Time("from", from),
		zap.Time("to", to),
		zap.Int("limit", limit),
		zap.String("accessToken", accessToken[:int(math.Min(float64(len(accessToken)), 10))]+"..."))

	_ = tenantID
	if accessToken != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+accessToken)
	}
	pr := &pb.PageRequest{Page: 1, PageSize: int32(limit)}
	if limit <= 0 {
		pr.PageSize = 100
	}
	dr := &pb.DateRange{From: timestamppb.New(from), To: timestamppb.New(to)}

	req := &pb.ListTransactionsRequest{Page: pr, DateRange: dr}

	g.logger.Debug("ListForExport gRPC request",
		zap.Int32("page", req.Page.Page),
		zap.Int32("pageSize", req.Page.PageSize),
		zap.Time("dateFrom", from),
		zap.Time("dateTo", to))

	res, err := g.client.ListTransactions(ctx, req)
	if err != nil {
		g.logger.Error("ListForExport gRPC call failed", zap.Error(err))
		return nil, err
	}

	transactions := res.GetTransactions()
	g.logger.Debug("ListForExport gRPC response",
		zap.Int("transactionsCount", len(transactions)))

	return transactions, nil
}

func mapType(t string) pb.TransactionType {
	switch t {
	case "income":
		return pb.TransactionType_TRANSACTION_TYPE_INCOME
	case "expense":
		return pb.TransactionType_TRANSACTION_TYPE_EXPENSE
	default:
		return pb.TransactionType_TRANSACTION_TYPE_UNSPECIFIED
	}
}

func (g *TransactionGRPCClient) SetSplit(ctx context.Context, tenant, token string, req *pb.SetTransactionSplitRequest) (*pb.Transaction, error) {
	res, err := g.client.SetTransactionSplit(budgetContext(ctx, tenant, token), req)
	return res.GetTransaction(), err
}
func (f *FakeTransactionClient) SetSplit(_ context.Context, _, _ string, _ *pb.SetTransactionSplitRequest) (*pb.Transaction, error) {
	return nil, fmt.Errorf("split requires a connected budget")
}
