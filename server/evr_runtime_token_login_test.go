package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A player who linked their headset with the code and has no password: the game they logged in with gets a token by the
// key its login declared, and nobody else does.
func TestRuntimeToken_ByTheGamesLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	routesOf := func(r *registrationRig) http.HandlerFunc {
		r.nk.sessionCache = NewLocalSessionCache(60, 60)
		routes := &gameTokenRoutes{}
		require.NoError(t, RegisterRuntimeTokenHTTP(NewRuntimeGoLogger(zap.NewNop()), r.nk.db, r.nk, routes))
		return routes.handler
	}
	h := routesOf(rig)
	key := strings.Repeat("0123456789abcdef", 4)
	sum := sha256.Sum256([]byte(key))
	declared := hex.EncodeToString(sum[:])
	ask := func(key string) (int, map[string]any) {
		w := postRuntimeToken(h, http.MethodPost, fmt.Sprintf(`{"login_key":%q}`, key))
		reply := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &reply)
		return w.Code, reply
	}
	refused := func(when, key string, want int) {
		t.Helper()
		code, reply := ask(key)
		require.Equal(t, want, code, when)
		require.Empty(t, reply, when)
	}
	const discordID = "800000000000000017"
	_, err := rig.nk.db.Exec("UPDATE users SET custom_id = NULL WHERE custom_id = $1", discordID)
	require.NoError(t, err)
	_, err = rig.nk.db.Exec("UPDATE users SET custom_id = $2, password = NULL, email = NULL WHERE id = $1", rig.host, discordID)
	require.NoError(t, err)
	given := func(when string) {
		t.Helper()
		code, reply := ask(key)
		require.Equal(t, http.StatusOK, code, when)
		require.Equal(t, rig.host.String(), reply["user_id"], when)
		require.Equal(t, discordID, reply["discord_id"], when)
		require.NotContains(t, reply, "refresh_token", when)
		userID, _, _, _, _, _, ok := parseToken([]byte(rig.nk.config.GetSession().EncryptionKey), reply["access_token"].(string))
		require.True(t, ok, when)
		require.Equal(t, rig.host, userID, when)
	}
	profile := loginProfileJSON(questBuild, strings.Replace(evrQuestDeclaration, `"social":1`, `"social":1,"login_key":"`+declared+`"`, 1))

	refused("before the login", key, http.StatusUnauthorized)

	// A headset that is linked to nobody: the login shows its code and gives no token.
	stranger := rig.login(t, loginTestXPID(), profile)
	require.Contains(t, fmt.Sprintf("%T", stranger), "LoginFailure")
	refused("a login that was refused", key, http.StatusUnauthorized)

	xpid := rig.linkedHeadset(t)
	socket := rig.openSocket(t)
	loginID, _ := socket.logIn(t, xpid, profile)
	given("logged in")
	refused("the hash, which the login shows, is no key", declared, http.StatusUnauthorized)
	refused("another key", strings.Repeat("a", 64), http.StatusUnauthorized)
	refused("no key at all", "", http.StatusBadRequest)

	// After a restart the login is given back, and the key with it.
	rig = rig.restart(t)
	h = routesOf(rig)
	refused("restarted", key, http.StatusUnauthorized)
	again := rig.openSocket(t)
	again.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, again.answer(t), rig.lastRestore())
	given("given back")

	// The game's matching socket may come back first; its login socket then joins the same login.
	rig = rig.restart(t)
	h = routesOf(rig)
	matching := rig.openSocket(t)
	matching.send(t, findRequest(loginID, xpid))
	require.Equal(t, answerFindRefused, matching.answer(t))
	given("given back to the matching socket")
	again = rig.openSocket(t)
	again.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, again.answer(t))
	given("given back to both")

	// A login under way has its user before it is decided: it gets nothing yet.
	params := loginParams(t, rig.loginSession(loginID))
	kept := params.loginKey.Swap(nil)
	refused("not decided yet", key, http.StatusUnauthorized)
	params.loginKey.Store(kept)
	given("decided")

	// A login that is refused leaves nothing, whatever it declared.
	rig.exec(t, "UPDATE users SET disable_time = now() WHERE id = $1", rig.host)
	otherKey := strings.Repeat("b", 64)
	otherSum := sha256.Sum256([]byte(otherKey))
	require.Contains(t, fmt.Sprintf("%T", rig.login(t, xpid, strings.Replace(profile, declared, hex.EncodeToString(otherSum[:]), 1))), "LoginFailure")
	refused("a disabled account", otherKey, http.StatusUnauthorized)
	rig.exec(t, "UPDATE users SET disable_time = '1970-01-01 00:00:00 UTC' WHERE id = $1", rig.host)

	require.NoError(t, matching.conn.Close())
	require.NoError(t, again.conn.Close())
	require.Eventually(t, func() bool { code, _ := ask(key); return code == http.StatusUnauthorized }, 5*time.Second, 20*time.Millisecond,
		"the game is gone")
}
