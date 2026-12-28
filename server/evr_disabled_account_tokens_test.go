package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// An account that an operator disabled gets no new token from one it already holds.

const (
	disableAccountSQL = "UPDATE users SET disable_time = now() WHERE id = $1"
	enableAccountSQL  = "UPDATE users SET disable_time = '1970-01-01 00:00:00 UTC' WHERE id = $1"
)

// tokenRig is a rig whose process can mint tokens, with nothing remembered of any token.
func tokenRig(t *testing.T, rig *registrationRig) *registrationRig {
	t.Helper()
	cache := NewLocalSessionCache(3_600, 3_600)
	t.Cleanup(cache.Stop)
	rig.nk.sessionCache = cache
	return rig
}

func (r *registrationRig) newAccount(t *testing.T) string {
	t.Helper()
	id := uuid.Must(uuid.NewV4())
	InsertUser(t, r.nk.db, id)
	return id.String()
}

func (r *registrationRig) deviceRefresh(refreshToken string) (string, error) {
	return DeviceAuthRefreshRpc(context.Background(), NewRuntimeGoLogger(zap.NewNop()), r.nk.db, r.nk, fmt.Sprintf(`{"refresh_token":%q}`, refreshToken))
}

func TestDisabledAccount_DeviceRefreshIsRefused(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	player, other := rig.newAccount(t), rig.newAccount(t)
	pair, err := mintDeviceAuthTokenPair(rig.nk, player, "player", "")
	require.NoError(t, err)
	others, err := mintDeviceAuthTokenPair(rig.nk, other, "other", "")
	require.NoError(t, err)
	_, invalid := rig.deviceRefresh("not-a-jwt")
	require.Error(t, invalid)

	// renews refreshes twice, the second time with what the first gave.
	renews := func(when, userID, refreshToken string) {
		t.Helper()
		for range 2 {
			out, err := rig.deviceRefresh(refreshToken)
			require.NoError(t, err, when)
			var answer struct {
				UserID       string `json:"user_id"`
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &answer), when)
			require.Equal(t, userID, answer.UserID, when)
			require.NotEmpty(t, answer.AccessToken, when)
			refreshToken = answer.RefreshToken
		}
	}
	refused := func(when string) {
		t.Helper()
		out, err := rig.deviceRefresh(pair.RefreshToken)
		require.Equal(t, invalid, err, when)
		require.Empty(t, out, when)
	}

	renews("before", player, pair.RefreshToken)
	require.NoError(t, rig.nk.UsersBanId(context.Background(), []string{player}))
	refused("at once")
	renews("another account", other, others.RefreshToken)

	rig = tokenRig(t, rig.restart(t))
	refused("after a restart")
	renews("another account, after a restart", other, others.RefreshToken)

	require.NoError(t, rig.nk.UsersUnbanId(context.Background(), []string{player}))
	renews("enabled again", player, pair.RefreshToken)

	rig.exec(t, "DELETE FROM users WHERE id = $1", player)
	refused("deleted")
}

// An impersonation ends with its eight hours, however often it is refreshed, and with the developer's own account.
func TestDisabledAccount_ImpersonationRefreshIsRefused(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	developer, target := rig.newAccount(t), rig.newAccount(t)
	ctx := sessionCtx(developer, "developer", nil)
	out, err := ImpersonateRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), rig.nk.db, rig.nk, fmt.Sprintf(`{"user_id":%q}`, target))
	require.NoError(t, err)
	_, invalid := rig.deviceRefresh("not-a-jwt")

	type tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	read := func(token string) (string, map[string]string, int64) {
		t.Helper()
		userID, _, vars, exp, _, _, ok := parseToken([]byte(rig.nk.config.GetSession().EncryptionKey), token)
		require.True(t, ok)
		return userID.String(), vars, exp
	}
	var first tokens
	require.NoError(t, json.Unmarshal([]byte(out), &first))
	_, _, end := read(first.RefreshToken)
	last := first.RefreshToken
	for range 3 {
		out, err = rig.deviceRefresh(last)
		require.NoError(t, err)
		var pair tokens
		require.NoError(t, json.Unmarshal([]byte(out), &pair))
		for _, token := range []string{pair.AccessToken, pair.RefreshToken} {
			userID, vars, exp := read(token)
			require.Equal(t, target, userID)
			require.Equal(t, developer, vars["impersonated_by"])
			require.LessOrEqual(t, exp, end)
		}
		last = pair.RefreshToken
	}

	// In its last minutes the access token ends with it too.
	soon := time.Now().Add(5 * time.Minute).Unix()
	short, _, err := rig.nk.AuthenticateTokenGenerate(target, "target", soon, map[string]string{"refresh": "true", "impersonated_by": developer})
	require.NoError(t, err)
	out, err = rig.deviceRefresh(short)
	require.NoError(t, err)
	var pair tokens
	require.NoError(t, json.Unmarshal([]byte(out), &pair))
	for _, token := range []string{pair.AccessToken, pair.RefreshToken} {
		_, _, exp := read(token)
		require.Equal(t, soon, exp)
	}

	rig.exec(t, disableAccountSQL, developer)
	for _, token := range []string{first.RefreshToken, last} {
		out, err = rig.deviceRefresh(token)
		require.Equal(t, invalid, err)
		require.Empty(t, out)
	}
	rig.exec(t, enableAccountSQL, developer)
	_, err = rig.deviceRefresh(last)
	require.NoError(t, err)
}

// The login goes on in this process, with the profile it began with, when only the database says the account is disabled.
func TestDisabledAccount_RuntimeTokenByLoginIsRefused(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	routes := &gameTokenRoutes{}
	require.NoError(t, RegisterRuntimeTokenHTTP(NewRuntimeGoLogger(zap.NewNop()), rig.nk.db, rig.nk, routes))
	key := strings.Repeat("fedcba9876543210", 4)
	sum := sha256.Sum256([]byte(key))
	ask := func(key string) (int, string) {
		w := postRuntimeToken(routes.handler, http.MethodPost, fmt.Sprintf(`{"login_key":%q}`, key))
		return w.Code, w.Body.String()
	}
	xpid := rig.linkedHeadset(t)
	rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild,
		strings.Replace(evrQuestDeclaration, `"social":1`, `"social":1,"login_key":"`+hex.EncodeToString(sum[:])+`"`, 1)))
	unknownCode, unknown := ask(strings.Repeat("0", 64))
	require.Equal(t, http.StatusUnauthorized, unknownCode)

	code, body := ask(key)
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, rig.host.String())

	rig.exec(t, disableAccountSQL, rig.host)
	code, body = ask(key)
	require.Equal(t, http.StatusUnauthorized, code)
	require.Equal(t, unknown, body, "the answer to a key of no login")

	rig.exec(t, enableAccountSQL, rig.host)
	code, body = ask(key)
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, rig.host.String())
}

func TestDisabledAccount_RuntimeTokenByPasswordIsRefused(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	routes := &gameTokenRoutes{}
	require.NoError(t, RegisterRuntimeTokenHTTP(NewRuntimeGoLogger(zap.NewNop()), rig.nk.db, rig.nk, routes))
	const discordID = "800000000000000031"
	name := GenerateString()
	player, _, _, err := rig.nk.AuthenticateEmail(context.Background(), name+"@example.invalid", "test-password", name, true)
	require.NoError(t, err)
	rig.exec(t, "UPDATE users SET custom_id = NULL WHERE custom_id = $1", discordID)
	rig.exec(t, "UPDATE users SET custom_id = $2 WHERE id = $1", player, discordID)
	ask := func(password string) (int, string) {
		w := postRuntimeToken(routes.handler, http.MethodPost, fmt.Sprintf(`{"discord_id":%q,"password":%q}`, discordID, password))
		return w.Code, w.Body.String()
	}
	wrongCode, wrong := ask("wrong-password")
	require.Equal(t, http.StatusUnauthorized, wrongCode)

	code, body := ask("test-password")
	require.Equal(t, http.StatusOK, code)
	var pair struct {
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &pair))
	_, err = rig.deviceRefresh(pair.RefreshToken)
	require.NoError(t, err)

	rig.exec(t, disableAccountSQL, player)
	code, body = ask("test-password")
	require.Equal(t, http.StatusUnauthorized, code)
	require.Equal(t, wrong, body)
	_, err = rig.deviceRefresh(pair.RefreshToken)
	require.Error(t, err, "the pair it was given before")
	require.Equal(t, StatusUnauthenticated, runtimeErrCode(t, err))
}

// The calls that make new tokens from the caller's access token, which is still accepted for a time.
func TestDisabledAccount_AccessTokenMakesNoNewTokens(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	logger := NewRuntimeGoLogger(zap.NewNop())
	const address = "192.0.2.31"
	target := rig.newAccount(t)
	atAddress := context.WithValue(context.Background(), runtime.RUNTIME_CTX_CLIENT_IP, address) //nolint:staticcheck

	var code string // the pending code of device/auth/verify
	calls := map[string]func(ctx context.Context) (string, error){
		"device/auth/issue": func(ctx context.Context) (string, error) {
			return DeviceAuthIssueRpc(ctx, logger, rig.nk.db, rig.nk, "")
		},
		"device/auth/verify": func(ctx context.Context) (string, error) {
			if code == "" {
				out, err := DeviceAuthRequestRpc(atAddress, logger, rig.nk.db, rig.nk, "")
				require.NoError(t, err)
				var asked struct {
					Code string `json:"code"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &asked))
				code = asked.Code
			}
			return DeviceAuthVerifyRpc(ctx, logger, rig.nk.db, rig.nk, codePayload(code))
		},
		"admin/impersonate": func(ctx context.Context) (string, error) {
			return ImpersonateRPC(ctx, logger, rig.nk.db, rig.nk, fmt.Sprintf(`{"user_id":%q}`, target))
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			caller := rig.newAccount(t)
			ctx := sessionCtx(caller, "caller", nil)

			rig.exec(t, disableAccountSQL, caller)
			out, err := call(ctx)
			require.Error(t, err)
			require.Equal(t, StatusUnauthenticated, runtimeErrCode(t, err))
			require.Empty(t, out)

			// A code the disabled account named is still pending: it is used up by the call below.
			rig.exec(t, enableAccountSQL, caller)
			out, err = call(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, out)
		})
	}

	t.Run("admin/impersonate of a disabled account", func(t *testing.T) {
		ctx := sessionCtx(rig.newAccount(t), "caller", nil)
		rig.exec(t, disableAccountSQL, target)
		out, err := calls["admin/impersonate"](ctx)
		require.Error(t, err)
		require.Equal(t, StatusPermissionDenied, runtimeErrCode(t, err))
		require.Empty(t, out)
	})
}
