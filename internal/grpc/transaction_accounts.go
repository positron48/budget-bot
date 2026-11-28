package grpc

import (
	pb "budget-bot/internal/pb/budget/v1"
	"context"
	"google.golang.org/grpc/metadata"
)

func budgetContext(ctx context.Context, tenant, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token, "x-tenant-id", tenant)
}

type AccountClient interface {
	List(ctx context.Context, tenant, token string) ([]*pb.TransactionAccountOption, error)
	SetDefault(ctx context.Context, tenant, token, currency, accountID string) error
}

type AccountGRPCClient struct{ client pb.AssetServiceClient }

func (g *AccountGRPCClient) List(ctx context.Context, tenant, token string) ([]*pb.TransactionAccountOption, error) {
	r, err := g.client.ListTransactionAccounts(budgetContext(ctx, tenant, token), &pb.ListTransactionAccountsRequest{})
	return r.GetAccounts(), err
}

func (g *AccountGRPCClient) SetDefault(ctx context.Context, tenant, token, currency, accountID string) error {
	_, err := g.client.SetDefaultTransactionAccount(budgetContext(ctx, tenant, token), &pb.SetDefaultTransactionAccountRequest{CurrencyCode: currency, AccountId: accountID})
	return err
}
