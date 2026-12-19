package grpc

import (
	"context"
	"testing"

	pb "budget-bot/internal/pb/budget/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type accountListRPC struct {
	pb.AssetServiceClient
	md  metadata.MD
	req *pb.ListAccountsRequest
}

func (f *accountListRPC) ListAccounts(ctx context.Context, req *pb.ListAccountsRequest, _ ...grpc.CallOption) (*pb.ListAccountsResponse, error) {
	f.md, _ = metadata.FromOutgoingContext(ctx)
	f.req = req
	return &pb.ListAccountsResponse{Accounts: []*pb.AssetAccount{{Kind: "bank", Name: "Card"}}}, nil
}

func TestAssetAccountsUseCurrentBudget(t *testing.T) {
	rpc := &accountListRPC{}
	client := &AccountGRPCClient{client: rpc}
	accounts, err := client.ListAssetAccounts(t.Context(), "selected", "current")
	require.NoError(t, err)
	require.Equal(t, []string{"selected"}, rpc.md.Get("x-tenant-id"))
	require.Equal(t, []string{"Bearer current"}, rpc.md.Get("authorization"))
	require.False(t, rpc.req.IncludeArchived)
	require.Len(t, accounts, 1)
	require.Equal(t, "Card", accounts[0].Name)
}
