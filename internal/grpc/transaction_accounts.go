package grpc

import (
	"context"

	pb "budget-bot/internal/pb/budget/v1"
	"google.golang.org/grpc/metadata"
)

func budgetContext(ctx context.Context, tenant, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token, "x-tenant-id", tenant)
}

type AccountClient interface {
	ListAssetAccounts(ctx context.Context, tenant, token string) ([]*pb.AssetAccount, error)
	List(ctx context.Context, tenant, token string) ([]*pb.TransactionAccountOption, error)
	SetDefault(ctx context.Context, tenant, token, currency, accountID string) error
}

type AccountGRPCClient struct{ client pb.AssetServiceClient }

// ListAssetAccounts reads current balances without requesting a converted total.
func (g *AccountGRPCClient) ListAssetAccounts(ctx context.Context, tenant, token string) ([]*pb.AssetAccount, error) {
	r, err := g.client.ListAccounts(budgetContext(ctx, tenant, token), &pb.ListAccountsRequest{})
	return r.GetAccounts(), err
}

func (g *AccountGRPCClient) List(ctx context.Context, tenant, token string) ([]*pb.TransactionAccountOption, error) {
	r, err := g.client.ListTransactionAccounts(budgetContext(ctx, tenant, token), &pb.ListTransactionAccountsRequest{})
	return r.GetAccounts(), err
}

func (g *AccountGRPCClient) SetDefault(ctx context.Context, tenant, token, currency, accountID string) error {
	_, err := g.client.SetDefaultTransactionAccount(budgetContext(ctx, tenant, token), &pb.SetDefaultTransactionAccountRequest{CurrencyCode: currency, AccountId: accountID})
	return err
}
