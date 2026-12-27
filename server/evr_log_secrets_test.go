package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Every secret in these tests is made up and says so, so that one search finds it wherever it is logged.
const madeUp = "made-up"

func requireNoSecretLogged(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	require.NotZero(t, logs.Len(), "nothing was logged")
	for _, e := range logs.All() {
		fields, err := json.Marshal(e.ContextMap())
		require.NoError(t, err)
		require.NotContains(t, e.Message+string(fields), madeUp, "%s: %s", e.Level, e.Message)
	}
}

// A socket's address carries its account's password when a game server or a client logs in with one. The line that says a
// socket connected names every key and has the values of the harmless ones only.
func TestNewSocketIsLoggedWithoutItsSecrets(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	rig := newRegistrationRig(t, zap.New(core))
	harmless := "&discordid=100000000000000009&guilds=100000000000000002&regions=default,us-east&tags=a,b&features=save_loadout,server_mute"
	secret := "&password=made-up%26password&auth=made-up-auth&token=made-up-token&newkey=made-up-value"
	conn, _, err := websocket.DefaultDialer.Dial(rig.url+harmless+secret, http.Header{"Authorization": {"Bearer " + rig.key}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	const connected = "New WebSocket session connected"
	require.Eventually(t, func() bool { return logs.FilterMessage(connected).Len() == 1 }, 5*time.Second, 10*time.Millisecond)
	logged, err := url.ParseQuery(logs.FilterMessage(connected).All()[0].ContextMap()["query"].(string))
	require.NoError(t, err)
	require.Equal(t, url.Values{
		"format": {"evr"}, "discordid": {"100000000000000009"}, "guilds": {"100000000000000002"}, "regions": {"default,us-east"},
		"tags": {"a,b"}, "features": {"save_loadout,server_mute"},
		"password": {"REDACTED"}, "auth": {"REDACTED"}, "token": {"REDACTED"}, "newkey": {"REDACTED"},
	}, logged)
	requireNoSecretLogged(t, logs)
}

// A sign-in or link request that does not parse is logged without its content, which has a code or a session token in it.
func TestUnreadableSignInRequestsAreLoggedWithoutTheirContent(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := NewRuntimeGoLogger(zap.New(core))
	for _, rpc := range []func() (string, error){
		func() (string, error) {
			return DiscordSignInRpc(context.Background(), logger, nil, nil, `{"code":"made-up-code"`)
		},
		func() (string, error) {
			return LinkDeviceRpc(context.Background(), logger, nil, nil, `{"sessionToken":"made-up-session-token"`)
		},
		func() (string, error) {
			return LinkUserIdDeviceRpc(context.Background(), logger, nil, nil, `{"code":"made-up-code"`)
		},
	} {
		_, err := rpc()
		require.Error(t, err)
	}
	require.Equal(t, 3, logs.FilterMessage("Unable to unmarshal payload").Len())
	requireNoSecretLogged(t, logs)
}

// Whoever has a device code can poll for the token of the account that confirms it: the code is not logged.
func TestDeviceCodesAreNotLogged(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger, nk := NewRuntimeGoLogger(zap.New(core)), &fakeDeviceAuthNK{}
	answer, err := DeviceAuthRequestRpc(newCallerCtx(), logger, nil, nk, "")
	require.NoError(t, err)
	var request struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal([]byte(answer), &request))
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, uuid.Must(uuid.NewV4()).String()) //nolint:staticcheck
	_, err = deviceAuthVerify(ctx, logger, nk, fakeDiscordLookup, newDeviceAuthRateLimiter(10, time.Minute), `{"code":"`+request.Code+`"}`)
	require.NoError(t, err)

	require.Equal(t, 2, logs.Len())
	for _, e := range logs.All() {
		require.NotContains(t, e.ContextMap(), "code", e.Message)
	}
}

// The address of an IPQS lookup has the API key in it, and a request that fails says its address.
func TestFailedIPQSLookupIsLoggedWithoutTheKey(t *testing.T) {
	for _, key := range []string{"made-up-key", "made-up-key\n"} { // the second one makes no address at all
		core, logs := observer.New(zapcore.DebugLevel)
		client := &IPQSClient{logger: zap.New(core), metrics: &testMetrics{}, apiKey: key}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := client.retrieve(ctx, "192.0.2.1")
		require.Error(t, err)
		client.onFailure(err)
		requireNoSecretLogged(t, logs)
	}
}
