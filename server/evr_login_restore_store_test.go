package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// storedLogins is how many logins are stored for a device or an account, by what the stored object says, and the size of
// the largest.
func (r *registrationRig) storedLogins(t *testing.T, field, value string) (n, size int) {
	t.Helper()
	require.NoError(t, r.nk.db.QueryRowContext(context.Background(),
		"SELECT count(*), COALESCE(max(length(value::text)), 0) FROM storage WHERE collection = 'StoredLogins' AND value->>'"+field+"' = $1", value).Scan(&n, &size))
	return n, size
}

// A device has one stored login however often it logs in, the last one, and that one can be given back.
func TestDeviceHasOneStoredLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	socket := rig.openSocket(t)
	earlier, _ := socket.logIn(t, xpid, loginProfileJSON(questBuild))
	const logins = 1000
	for range logins - 2 {
		socket := rig.openSocket(t)
		socket.logIn(t, xpid, loginProfileJSON(questBuild))
		_ = socket.conn.Close()
	}
	last, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	n, _ := rig.storedLogins(t, "xpid", xpid.String())
	require.Equal(t, 1, n, "stored logins after %d logins of one device", logins)

	rig = rig.restart(t)
	socket = rig.openSocket(t)
	socket.send(t, profileRequest(earlier, xpid))
	require.Zero(t, socket.answer(t))
	require.Equal(t, "unknown", rig.lastRestore())
	socket = rig.openSocket(t)
	socket.send(t, profileRequest(last, xpid))
	require.Equal(t, answerProfile, socket.answer(t))
}

// What is stored for a login is small, whatever its client sends.
func TestStoredLoginIsSmall(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	rig.evr.config.GetSocket().MaxMessageSizeBytes = 1 << 20
	text := strings.Repeat("x", 120)
	plugins := make([]string, 64)
	for i := range plugins {
		plugins[i] = fmt.Sprintf(`{"name":"%d%s","file":"%s","enabled":true,"error":"%s","ver":"%s"}`, i, text, text, text, text)
	}
	report := "[" + strings.Join(plugins, ",") + "]"
	for _, tc := range []struct {
		name, profile string
		stored        int
	}{
		{"a long plugin report of EVR-Runtime", loginProfileJSON(questBuild, strings.Replace(evrQuestDeclaration, `"social":1`, `"social":1,"plugins":`+report, 1)), 1},
		{"a long plugin report of nevr-runtime", loginProfileJSON(questBuild, `"nevr_plugins":`+report), 1},
		{"a long name", loginProfileJSON(questBuild, `"displayname":"`+strings.Repeat("n", 60_000)+`"`), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Greater(t, len(tc.profile), 20_000)
			xpid := rig.linkedHeadset(t)
			loginID, _ := rig.openSocket(t).logIn(t, xpid, tc.profile)
			kind := loginParams(t, rig.loginSession(loginID)).RuntimeKind()
			n, size := rig.storedLogins(t, "xpid", xpid.String())
			require.LessOrEqual(t, size, 4200, "bytes stored") // the database puts a space after each comma
			require.Equal(t, tc.stored, n)
			t.Logf("%d bytes sent, %d stored", len(tc.profile), size)
			if tc.stored == 1 {
				again := rig.restart(t)
				socket := again.openSocket(t)
				socket.send(t, profileRequest(loginID, xpid))
				require.Equal(t, answerProfile, socket.answer(t))
				require.Equal(t, kind, loginParams(t, again.loginSession(loginID)).RuntimeKind())
			}
		})
	}
}

// A player who logs in with a token links every device id their game claims. Only so many of them have a stored login.
func TestAccountHasFewStoredLogins(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	for range 45 {
		socket := rig.openSocket(t, "Authorization", "Bearer "+rig.token)
		socket.logIn(t, loginTestXPID(), loginProfileJSON(questBuild))
		_ = socket.conn.Close()
	}
	n, _ := rig.storedLogins(t, "user_id", rig.host.String())
	require.NotZero(t, n)
	require.LessOrEqual(t, n, 32)
}

// A request that says no platform, only an account id, names the login of that account id's device whichever platform it is of.
func TestLoginIsGivenBackByAccountIDAlone(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	for _, platform := range []evr.PlatformCode{evr.STM, evr.OVR_ORG, evr.DMO} {
		xpid := loginTestXPID()
		xpid.PlatformCode = platform
		_, err := rig.nk.db.Exec("INSERT INTO user_device (id, user_id) VALUES ($1, $2)", xpid.String(), rig.host)
		require.NoError(t, err)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		again := rig.restart(t)
		socket := again.openSocket(t)
		socket.send(t, &evr.GenericMessage{Session: loginID, AcctId: xpid.AccountId, MessageType: evr.ToSymbol("ovr_social_member_data")})
		require.Eventually(t, func() bool { return again.loginSession(loginID) != nil }, 5*time.Second, 5*time.Millisecond, "%s", xpid)
	}
}

// A socket on which a request names an unknown login, without being closed for it, is closed at the third. Each is counted
// and logged, without the id that was named. The player whose device it said it was is given their login back all the same.
func TestThreeFailedLookupsCloseTheSocket(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	core, logged := observer.New(zap.InfoLevel)
	rig = startRegistrationRig(t, zap.New(core), rig.nk.db, rig.guilds, rig.host, rig.guild)

	socket := rig.openSocket(t)
	for i := range 3 {
		guess := uuid.Must(uuid.NewV1())
		socket.send(t, &evr.UpdateClientProfile{LoginSessionID: guess, XPID: xpid})
		if i < 2 {
			require.NoError(t, socket.conn.SetReadDeadline(time.Now().Add(20*time.Second)))
			_, data, err := socket.conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, unrequireBytes, data)
		} else {
			require.Zero(t, socket.answer(t))
		}
		require.EqualValues(t, i+1, rig.metrics.count("login_restore"))
		require.Equal(t, "unknown", rig.lastRestore())
		require.Equal(t, i+1, logged.FilterMessage("Login not given back").Len())
		for _, line := range logged.All() {
			text := strings.ToLower(line.Message + fmt.Sprint(line.ContextMap()))
			require.NotContains(t, text, guess.String())
			require.NotContains(t, text, strings.ReplaceAll(guess.String(), "-", ""))
		}
	}

	socket = rig.openSocket(t)
	socket.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, socket.answer(t))
}
