package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// The 30-day refresh token of the device flow is for device/auth/refresh only. As a Bearer the API, the RPCs and the
// sockets refuse it, and they take the access token that came with it as before: with the player's Discord id in it, as
// nearly every one has, without, and with the mark of an impersonation.
func TestRefreshToken_IsNoBearer(t *testing.T) {
	e := newSessionVarsEnv(t)
	player := portalTestUser(t, e.db)
	const discordID = "800000000000000051"
	pair, err := mintDeviceAuthTokenPair(e.nk, player, player, discordID)
	require.NoError(t, err)
	bare, err := mintDeviceAuthTokenPair(e.nk, player, player, "")
	require.NoError(t, err)
	tokenWith := func(vars map[string]string) string {
		t.Helper()
		token, _, err := e.nk.AuthenticateTokenGenerate(player, player, time.Now().Add(time.Hour).Unix(), vars)
		require.NoError(t, err)
		return token
	}
	developer := portalTestUser(t, e.db)

	apiServer, _ := NewAPIServer(t, &Runtime{
		rpcFunctions: map[string]RuntimeRpcFunction{
			"whoami": func(_ context.Context, _, _ map[string][]string, userID, _ string, _ map[string]string, _ int64, _, _, _, _, _ string) (string, error, codes.Code) {
				return fmt.Sprintf(`{"user_id":%q}`, userID), nil, codes.OK
			}},
		beforeReqFunctions: &RuntimeBeforeReqFunctions{}, afterReqFunctions: &RuntimeAfterReqFunctions{},
	})
	defer func() { _ = apiServer.db.Close() }()
	defer apiServer.Stop()
	request := func(method, path, token, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", cfg.GetSocket().Port, path), strings.NewReader(body))
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	require.Eventually(t, func() bool {
		code, _ := request(http.MethodGet, "/healthcheck", "", "")
		return code == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond)

	// A socket route answers a plain GET with 401 when the token is refused, and with 400 when it is let in: the request is
	// no websocket handshake.
	for _, tc := range []struct {
		name, token  string
		api, sockets int
		grpc         codes.Code
	}{
		{"the refresh token", pair.RefreshToken, http.StatusUnauthorized, http.StatusUnauthorized, codes.Unauthenticated},
		{"a refresh token without a Discord id", bare.RefreshToken, http.StatusUnauthorized, http.StatusUnauthorized, codes.Unauthenticated},
		{"an impersonation's refresh token", tokenWith(map[string]string{"refresh": "true", "impersonated_by": developer}),
			http.StatusUnauthorized, http.StatusUnauthorized, codes.Unauthenticated},
		{"the access token", pair.AccessToken, http.StatusOK, http.StatusBadRequest, codes.OK},
		{"an access token without a Discord id", bare.AccessToken, http.StatusOK, http.StatusBadRequest, codes.OK},
		{"an impersonation's access token", tokenWith(map[string]string{"impersonated_by": developer}), http.StatusOK, http.StatusBadRequest, codes.OK},
		{"an impersonation's access token with a Discord id", tokenWith(map[string]string{"did": discordID, "impersonated_by": developer}),
			http.StatusOK, http.StatusBadRequest, codes.OK},
	} {
		code, body := request(http.MethodPost, "/v2/rpc/whoami?unwrap", tc.token, "")
		require.Equal(t, tc.api, code, "%s: an RPC over HTTP", tc.name)
		require.Equal(t, tc.api == http.StatusOK, strings.Contains(body, player), "%s: an RPC over HTTP", tc.name)
		code, _ = request(http.MethodPost, "/v2/storage", tc.token, `{"object_ids":[]}`)
		require.Equal(t, tc.api, code, "%s: the API over HTTP", tc.name)
		for _, method := range []string{"/nakama.api.Nakama/RpcFunc", "/nakama.api.Nakama/ReadStorageObjects"} {
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tc.token))
			_, err := securityInterceptorFunc(logger, cfg, e.nk.sessionCache, ctx, &api.Rpc{}, &grpc.UnaryServerInfo{FullMethod: method})
			require.Equal(t, tc.grpc, status.Code(err), "%s: gRPC %s", tc.name, method)
		}
		for _, path := range []string{"/ws?format=json", "/ws?format=protobuf", "/ws?format=evr", "/ws/nevr?x=1"} {
			code, _ = request(http.MethodGet, path+"&token="+tc.token, "", "")
			require.Equal(t, tc.sockets, code, "%s: %s, in the query", tc.name, path)
			code, _ = request(http.MethodGet, path, tc.token, "")
			require.Equal(t, tc.sockets, code, "%s: %s, in the header", tc.name, path)
		}
	}

	out, err := DeviceAuthRefreshRpc(context.Background(), NewRuntimeGoLogger(loggerForTest(t)), e.db, e.nk, fmt.Sprintf(`{"refresh_token":%q}`, pair.RefreshToken))
	require.NoError(t, err, "it still refreshes")
	var next struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &next))
	code, _ := request(http.MethodPost, "/v2/rpc/whoami?unwrap", next.AccessToken, "")
	require.Equal(t, http.StatusOK, code)
}
