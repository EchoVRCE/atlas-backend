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

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

// An impersonation is its two tokens and their refresh, for eight hours. Nothing it calls gives it another token, and it
// leaves nothing on the account that somebody could log in with afterwards.

// The same account, without the mark, does all of it.
func TestImpersonatedCaller_MakesNoNewTokens(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	logger := NewRuntimeGoLogger(zap.NewNop())
	developer, player, another := rig.newAccount(t), rig.newAccount(t), rig.newAccount(t)
	atAddress := context.WithValue(context.Background(), runtime.RUNTIME_CTX_CLIENT_IP, "192.0.2.41") //nolint:staticcheck
	key := []byte(rig.nk.config.GetSession().EncryptionKey)

	impersonate := func(ctx context.Context, target string) (string, error) {
		return ImpersonateRPC(ctx, logger, rig.nk.db, rig.nk, fmt.Sprintf(`{"user_id":%q}`, target))
	}
	out, err := impersonate(sessionCtx(developer, "developer", nil), player)
	require.NoError(t, err)
	var impersonation struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &impersonation))
	refreshed, err := rig.deviceRefresh(impersonation.RefreshToken)
	require.NoError(t, err)
	var next struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal([]byte(refreshed), &next))

	impersonated := map[string]context.Context{}
	for name, token := range map[string]string{
		"the access token":                 impersonation.AccessToken,
		"the refresh token":                impersonation.RefreshToken,
		"the access token after a refresh": next.AccessToken,
	} {
		userID, username, vars, _, _, _, ok := parseToken(key, token)
		require.True(t, ok, name)
		require.Equal(t, player, userID.String(), name)
		require.Equal(t, developer, vars["impersonated_by"], name)
		impersonated[name] = sessionCtx(player, username, vars)
	}
	own := sessionCtx(player, "player", map[string]string{"did": "1"})
	refused := func(t *testing.T, call func(ctx context.Context) (string, error)) {
		t.Helper()
		for name, ctx := range impersonated {
			out, err := call(ctx)
			require.Error(t, err, name)
			require.Equal(t, StatusPermissionDenied, runtimeErrCode(t, err), name)
			require.Empty(t, out, name)
		}
	}

	t.Run("device/auth/verify", func(t *testing.T) {
		out, err := DeviceAuthRequestRpc(atAddress, logger, rig.nk.db, rig.nk, "")
		require.NoError(t, err)
		var asked struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &asked))
		poll := func() map[string]any {
			t.Helper()
			out, err := DeviceAuthPollRpc(atAddress, logger, rig.nk.db, rig.nk, codePayload(asked.Code))
			require.NoError(t, err)
			answer := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(out), &answer))
			return answer
		}
		verify := func(ctx context.Context) (string, error) {
			return DeviceAuthVerifyRpc(ctx, logger, rig.nk.db, rig.nk, codePayload(asked.Code))
		}
		refused(t, verify)
		require.Equal(t, map[string]any{"status": "pending"}, poll(), "the code is as it was")

		_, err = verify(own)
		require.NoError(t, err)
		answer := poll()
		require.Equal(t, "verified", answer["status"])
		require.Equal(t, player, answer["user_id"])
		require.NotEmpty(t, answer["access_token"])
		require.NotEmpty(t, answer["refresh_token"])
	})

	t.Run("admin/impersonate", func(t *testing.T) {
		call := func(ctx context.Context) (string, error) { return impersonate(ctx, another) }
		refused(t, call)

		out, err := call(own)
		require.NoError(t, err)
		var answer struct {
			AccessToken string `json:"access_token"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &answer))
		userID, _, vars, _, _, _, ok := parseToken(key, answer.AccessToken)
		require.True(t, ok)
		require.Equal(t, another, userID.String())
		require.Equal(t, player, vars["impersonated_by"], "the one who asked")
	})

	t.Run("device/auth/issue", func(t *testing.T) {
		call := func(ctx context.Context) (string, error) {
			return DeviceAuthIssueRpc(ctx, logger, rig.nk.db, rig.nk, "")
		}
		refused(t, call)
		_, err := call(own)
		require.NoError(t, err)
	})
}

// A game that logs in on a socket opened with an impersonation's token gets no token by the key of that login, nor after a
// restart, when a socket without that token names the login.
func TestImpersonatedCaller_RuntimeTokenByLoginIsRefused(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	for _, tc := range []struct {
		name string
		vars map[string]string
		want int
	}{
		{"an impersonation's token", map[string]string{"impersonated_by": "00000000-0000-4000-8000-000000000041"}, http.StatusUnauthorized},
		{"the player's own token", map[string]string{"did": "1"}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
			key := strings.Repeat("0f1e2d3c4b5a6978", 4)
			ask := func() int {
				routes := &gameTokenRoutes{}
				require.NoError(t, RegisterRuntimeTokenHTTP(NewRuntimeGoLogger(zap.NewNop()), rig.nk.db, rig.nk, routes))
				return postRuntimeToken(routes.handler, http.MethodPost, fmt.Sprintf(`{"login_key":%q}`, key)).Code
			}
			sum := sha256.Sum256([]byte(key))
			profile := loginProfileJSON(questBuild, strings.Replace(evrQuestDeclaration, `"social":1`, `"social":1,"login_key":"`+hex.EncodeToString(sum[:])+`"`, 1))
			token, _, err := rig.nk.AuthenticateTokenGenerate(rig.host.String(), "host", time.Now().Add(time.Hour).Unix(), tc.vars)
			require.NoError(t, err)

			xpid := rig.linkedHeadset(t)
			loginID, _ := rig.openSocket(t, "Authorization", "Bearer "+token).logIn(t, xpid, profile)
			require.Equal(t, tc.want, ask(), "logged in")

			rig = tokenRig(t, rig.restart(t))
			socket := rig.openSocket(t)
			socket.send(t, profileRequest(loginID, xpid))
			_ = socket.answer(t)
			require.Equal(t, tc.want, ask(), "after a restart")
		})
	}
}

// The refused calls are not the player's: he has all his attempts at a code still.
func TestImpersonatedCaller_UsesUpNoAttemptsOfThePlayer(t *testing.T) {
	rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
	logger := NewRuntimeGoLogger(zap.NewNop())
	player, developer := rig.newAccount(t), rig.newAccount(t)
	atAddress := context.WithValue(context.Background(), runtime.RUNTIME_CTX_CLIENT_IP, "192.0.2.42") //nolint:staticcheck
	out, err := DeviceAuthRequestRpc(atAddress, logger, rig.nk.db, rig.nk, "")
	require.NoError(t, err)
	var asked struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &asked))
	verify := func(vars map[string]string) error {
		_, err := DeviceAuthVerifyRpc(sessionCtx(player, "player", vars), logger, rig.nk.db, rig.nk, codePayload(asked.Code))
		return err
	}

	for range deviceAuthVerifyPerMinute + 2 {
		require.Error(t, verify(map[string]string{"impersonated_by": developer}))
	}
	require.NoError(t, verify(map[string]string{"did": "1"}), "the player's own call")
}

// ownAndImpersonated are the vars of a token of the player's own and of an impersonation's.
var ownAndImpersonated = []struct {
	name         string
	vars         map[string]string
	impersonated bool
}{
	{"an impersonation's token", map[string]string{"impersonated_by": "00000000-0000-4000-8000-000000000042"}, true},
	{"the player's own token", map[string]string{"did": "1"}, false},
}

func (r *registrationRig) tokenOf(t *testing.T, p *loginPlayer, vars map[string]string) string {
	t.Helper()
	token, _, err := r.nk.AuthenticateTokenGenerate(p.id.String(), p.name, time.Now().Add(time.Hour).Unix(), vars)
	require.NoError(t, err)
	return token
}

// A headset that nobody has yet is linked by a login on the player's own socket, not on an impersonation's. With one that
// is linked already an impersonation logs in.
func TestImpersonatedCaller_LoginLinksNoHeadset(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	for _, tc := range ownAndImpersonated {
		t.Run(tc.name, func(t *testing.T) {
			rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
			player := rig.player(t, "")
			before := unlinkTestDevices(t, rig.nk.db, player.id.String())
			require.Len(t, before, 1)
			token, headset := rig.tokenOf(t, player, tc.vars), loginTestXPID()

			answer := logIn(t, rig.dialGame(t, player, token, nil), headset)
			after := unlinkTestDevices(t, rig.nk.db, player.id.String())
			later := logIn(t, rig.dialGame(t, player, rig.key, nil), headset) // without a token
			if tc.impersonated {
				require.Equal(t, before, after)
				require.Contains(t, refusal(t, answer), "an impersonated session cannot link a headset")
				refusal(t, later)
			} else {
				require.ElementsMatch(t, append(before, headset.String()), after)
				require.Equal(t, player.id, rig.loggedIn(t, answer))
				require.Equal(t, player.id, rig.loggedIn(t, later))
			}
			require.Equal(t, player.id, rig.loggedIn(t, logIn(t, rig.dialGame(t, player, token, nil), player.headset)), "the player's headset")
		})
	}
}

// An account without a password gets its first one from a login on the player's own socket, not on an impersonation's,
// which logs in all the same.
func TestImpersonatedCaller_LoginSetsNoPassword(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	for _, tc := range ownAndImpersonated {
		t.Run(tc.name, func(t *testing.T) {
			rig := tokenRig(t, newRegistrationRig(t, zap.NewNop()))
			player := rig.player(t, "")
			socket := rig.dialGame(t, player, rig.tokenOf(t, player, tc.vars), player.address("first-password"))
			require.Equal(t, player.id, rig.loggedIn(t, logIn(t, socket, player.headset)))

			email, password, _ := rig.account(t, player.id)
			if tc.impersonated {
				require.False(t, email.Valid, "the account has a mail address")
				require.Nil(t, password, "the account has a password")
			} else {
				require.True(t, email.Valid)
				require.NoError(t, bcrypt.CompareHashAndPassword(password, []byte("first-password")))
			}
		})
	}
}
