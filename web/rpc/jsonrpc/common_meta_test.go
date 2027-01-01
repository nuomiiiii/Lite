package jsonrpc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/stretchr/testify/require"
)

func TestGetMeNilMetaDoesNotPanic(t *testing.T) {
	var result any
	var rpcErr *rpc.JsonRpcError
	require.NotPanics(t, func() {
		result, rpcErr = getMe(context.Background(), &rpc.JsonRpcRequest{})
	})
	require.Nil(t, rpcErr)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var payload struct {
		LoggedIn bool `json:"logged_in"`
	}
	require.NoError(t, json.Unmarshal(raw, &payload))
	if payload.LoggedIn {
		t.Fatal("nil meta must be treated as a guest")
	}
}

func TestGetMeReturnsAvatarURLForLoggedInUser(t *testing.T) {
	ctx := rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{
		Principal: rpc.PrincipalFromRole(rpc.RoleAdmin),
		User: &models.User{
			UUID:          "user-1",
			Username:      "admin",
			AvatarVersion: "face_v1",
		},
	})
	result, rpcErr := getMe(ctx, &rpc.JsonRpcRequest{})
	require.Nil(t, rpcErr)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var payload struct {
		LoggedIn  bool   `json:"logged_in"`
		AvatarURL string `json:"avatar_url"`
	}
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.True(t, payload.LoggedIn)
	require.Equal(t, "/api/admin/account/avatar/face_v1", payload.AvatarURL)
}

func TestIsLoginFromCtxNilMetaIsGuest(t *testing.T) {
	if isLoginFromCtx(context.Background()) {
		t.Fatal("missing RPC meta must not be treated as admin")
	}
	if isLoginFromCtx(rpc.NewContextWithMeta(context.Background(), nil)) {
		t.Fatal("nil meta argument must not be treated as admin")
	}
}

func TestGetMePrincipalAgentReturnsClientUUIDNotToken(t *testing.T) {
	ctx := rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{
		Principal:   rpc.NewAgentPrincipal("agent-uuid-123"),
		ClientUUID:  "agent-uuid-123",
		ClientToken: "super-secret-agent-token",
	})
	result, rpcErr := getMe(ctx, &rpc.JsonRpcRequest{})
	require.Nil(t, rpcErr)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var payload struct {
		LoggedIn bool   `json:"logged_in"`
		UUID     string `json:"uuid"`
	}
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.True(t, payload.LoggedIn)
	require.Equal(t, "agent-uuid-123", payload.UUID)

	// When lookup fails with unknown token and empty ClientUUID, token must NOT leak as UUID.
	ctxUnknown := rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{
		Principal:   rpc.NewAgentPrincipal(""),
		ClientToken: "nonexistent-secret-token",
	})
	resultUnknown, rpcErr := getMe(ctxUnknown, &rpc.JsonRpcRequest{})
	require.Nil(t, rpcErr)
	rawUnknown, err := json.Marshal(resultUnknown)
	require.NoError(t, err)
	payload = struct {
		LoggedIn bool   `json:"logged_in"`
		UUID     string `json:"uuid"`
	}{}
	require.NoError(t, json.Unmarshal(rawUnknown, &payload))
	require.Equal(t, "", payload.UUID)
}

func TestSummarizePingRecords(t *testing.T) {
	base := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	records := []models.PingRecord{
		{TaskId: 1, Client: "c1", Time: base, Value: 10},
		{TaskId: 1, Client: "c1", Time: base.Add(time.Minute), Value: 20},
		{TaskId: 1, Client: "c1", Time: base.Add(2 * time.Minute), Value: -1},
		{TaskId: 1, Client: "c1", Time: base.Add(3 * time.Minute), Value: 30},
		{TaskId: 2, Client: "c1", Time: base.Add(4 * time.Minute), Value: 999},
	}
	summary := summarizePingRecords(records, 1, "c1", true)
	require.Equal(t, 4, summary.Total)
	require.Equal(t, 3, summary.Valid)
	require.Equal(t, 25.0, summary.Loss)
	require.Equal(t, 10.0, summary.Min)
	require.Equal(t, 30.0, summary.Max)
	require.Equal(t, 20.0, summary.Avg)
	require.Equal(t, 30.0, summary.Latest)
	require.Equal(t, 20.0, summary.P50)
	require.Greater(t, summary.P99, 29.0)
}
