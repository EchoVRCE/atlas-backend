package server

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

// setPassword gives the rig's player a password, and returns what a socket that brings it has in its address.
func (r *registrationRig) setPassword(t *testing.T, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	var discordID string
	require.NoError(t, r.nk.db.QueryRow("UPDATE users SET email = $2, password = $3, custom_id = COALESCE(custom_id, $4) WHERE id = $1 RETURNING custom_id",
		r.host, r.host.String()+"@example.com", hash, fmt.Sprint(200_000_000_000_000_000+rand.Uint64N(1_000_000_000_000_000))).Scan(&discordID))
	return "&discordid=" + discordID + "&password=" + password
}

// openSocketAs opens a socket that brings nothing, the player's token, or the password that is in this address.
func (r *registrationRig) openSocketAs(t *testing.T, proof, password string) *gameSocket {
	t.Helper()
	switch proof {
	case "a token":
		return r.openSocket(t, "Authorization", "Bearer "+r.token)
	case "a password":
		url := r.url
		defer func() { r.url = url }()
		r.url += password
	}
	return r.openSocket(t)
}

// The login of an account with a password is given back to the matching socket. Its login socket is then only a socket that
// brings the password or the token, whatever the matching socket brought: not one that knows the player's device and has
// their address, as everybody in their house does.
func TestLoginSocketBringsTheSecretAgain(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	for _, login := range []string{"a password", "a token"} {
		for _, matching := range []string{"nothing", "a password", "a token"} {
			t.Run(fmt.Sprintf("login with %s, matching socket with %s", login, matching), func(t *testing.T) {
				rig := newRegistrationRig(t, zap.NewNop())
				xpid := rig.linkedHeadset(t)
				password := rig.setPassword(t, "correct-horse")
				loginID, _ := rig.openSocketAs(t, login, password).logIn(t, xpid, loginProfileJSON(questBuild))
				rig = rig.restart(t)
				socket := rig.openSocketAs(t, matching, password)
				socket.send(t, findRequest(loginID, xpid))
				require.Equal(t, answerFindRefused, socket.answer(t))
				alone := rig.loginSession(loginID)
				require.NotNil(t, alone)

				stranger := rig.openSocket(t)
				stranger.send(t, remoteLog(xpid))
				stranger.send(t, profileRequest(loginID, xpid))
				require.Zero(t, stranger.answer(t), "a stranger is served")
				require.Equal(t, "login_socket_refused", rig.lastRestore())
				require.Same(t, alone, rig.loginSession(loginID))

				for _, proof := range []string{"a password", "a token"} {
					if proof == login {
						socket = rig.openSocketAs(t, proof, password)
						socket.send(t, remoteLog(xpid))
						socket.send(t, profileRequest(loginID, xpid))
						require.Equal(t, answerProfile, socket.answer(t))
						require.Equal(t, "login_socket", rig.lastRestore())
						require.NotSame(t, alone, rig.loginSession(loginID))
					}
				}
			})
		}
	}
}

// A login that came with a password or a token is given back without them, at its own address. Not once the password was
// changed or taken away: the stored login is deleted at the first request that names it. Nor once the token has expired, but
// then it stays, for a socket that brings a newer one.
func TestChangedSecretEndsTheStoredLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	exec := func(t *testing.T, r *registrationRig, query string, args ...any) {
		t.Helper()
		result, err := r.nk.db.Exec(query, args...)
		require.NoError(t, err)
		n, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	}
	changePassword := func(t *testing.T, r *registrationRig, _ evr.EvrId) { r.setPassword(t, "battery-staple") }
	samePassword := func(t *testing.T, r *registrationRig, _ evr.EvrId) { r.setPassword(t, "correct-horse") }
	for _, tc := range []struct {
		login, name string
		change      func(t *testing.T, r *registrationRig, xpid evr.EvrId)
		reason      string
	}{
		{"a password", "nothing changed", nil, "restored"},
		{"a token", "nothing changed", nil, "restored"},
		{"a password", "the password was changed", changePassword, "password"},
		{"a token", "the password was changed", changePassword, "password"},
		{"a password", "the same password was set again", samePassword, "password"},
		{"a password", "the password was taken away", func(t *testing.T, r *registrationRig, _ evr.EvrId) {
			exec(t, r, "UPDATE users SET email = NULL, password = NULL WHERE id = $1", r.host)
		}, "password"},
		{"a token", "the token has expired", func(t *testing.T, r *registrationRig, xpid evr.EvrId) {
			exec(t, r, "UPDATE storage SET value = jsonb_set(value, '{token_expiry}', to_jsonb($2::bigint)) WHERE collection = 'StoredLogins' AND value->>'xpid' = $1",
				xpid.String(), time.Now().Add(-time.Second).Unix())
		}, "token"},
	} {
		t.Run("a login with "+tc.login+", "+tc.name, func(t *testing.T) {
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			password := rig.setPassword(t, "correct-horse")
			var hash []byte
			require.NoError(t, rig.nk.db.QueryRow("SELECT password FROM users WHERE id = $1", rig.host).Scan(&hash))
			expiry := time.Now().Add(37 * time.Minute).Unix()
			rig.token, _ = generateTokenWithExpiry(rig.evr.config.GetSession().EncryptionKey, uuid.Must(uuid.NewV4()).String(), time.Now().Unix(), rig.host.String(), "host", nil, expiry)
			loginID, _ := rig.openSocketAs(t, tc.login, password).logIn(t, xpid, loginProfileJSON(questBuild))

			var stored, storedExpiry string
			require.NoError(t, rig.nk.db.QueryRow("SELECT value::text, COALESCE(value->>'token_expiry', '') FROM storage WHERE collection = 'StoredLogins' AND value->>'xpid' = $1", xpid.String()).Scan(&stored, &storedExpiry))
			for _, secret := range []string{string(hash), hex.EncodeToString(hash), base64.StdEncoding.EncodeToString(hash), "correct-horse", rig.token} {
				require.NotContains(t, stored, secret)
			}
			if tc.change != nil {
				tc.change(t, rig, xpid)
			}
			rig = rig.restart(t)
			socket := rig.openSocket(t)
			socket.send(t, findRequest(loginID, xpid))
			if tc.reason == "restored" {
				require.Equal(t, answerFindRefused, socket.answer(t))
				require.Equal(t, map[string]string{"a password": "", "a token": strconv.FormatInt(expiry, 10)}[tc.login], storedExpiry)
				return
			}
			require.Zero(t, socket.answer(t), "it was given back")
			require.Equal(t, tc.reason, rig.lastRestore())
			n, _ := rig.storedLogins(t, "xpid", xpid.String())
			require.Equal(t, map[string]int{"password": 0, "token": 1}[tc.reason], n, "stored logins")
			require.Nil(t, rig.loginSession(loginID))
		})
	}
}

// A stored login is deleted when it is refused for good, and only then.
func TestRefusedLoginIsDeletedIfItIsOver(t *testing.T) {
	stranger := uuid.Must(uuid.NewV4())
	for _, tc := range []struct {
		name, change string
		args         func(r *registrationRig, xpid evr.EvrId) []any
		message      string
		headers      []string
		reason       string
		stored       int
	}{
		{name: "the headset was unlinked", change: "DELETE FROM user_device WHERE id = $1", args: func(_ *registrationRig, xpid evr.EvrId) []any { return []any{xpid.String()} }, reason: "account"},
		{name: "the headset was linked to another account", change: "UPDATE user_device SET user_id = $1 WHERE id = $2", args: func(r *registrationRig, xpid evr.EvrId) []any {
			InsertUser(t, r.nk.db, stranger)
			return []any{stranger, xpid.String()}
		}, reason: "account"},
		{name: "the account was banned", change: "UPDATE users SET disable_time = now() WHERE id = $1", args: func(r *registrationRig, _ evr.EvrId) []any { return []any{r.host} }, reason: "login_refused"},
		{name: "logins are off for a while", message: "Back at noon.", reason: "logins_disabled", stored: 1},
		{name: "somebody names it from elsewhere", headers: []string{"CF-Connecting-IP", "198.51.100.7"}, reason: "address", stored: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
			if tc.change != "" {
				_, err := rig.nk.db.Exec(tc.change, tc.args(rig, xpid)...)
				require.NoError(t, err)
			}
			ServiceSettingsUpdate(&ServiceSettingsData{RestoreLoginSessions: true, DisableLoginMessage: tc.message})
			rig = rig.restart(t)

			// Naming another login of the device deletes nothing.
			socket := rig.openSocket(t)
			socket.send(t, profileRequest(uuid.Must(uuid.NewV1()), xpid))
			require.Zero(t, socket.answer(t))
			require.Equal(t, "unknown", rig.lastRestore())
			n, _ := rig.storedLogins(t, "xpid", xpid.String())
			require.Equal(t, 1, n)

			socket = rig.openSocket(t, tc.headers...)
			socket.send(t, profileRequest(loginID, xpid))
			require.Zero(t, socket.answer(t))
			require.Equal(t, tc.reason, rig.lastRestore())
			n, _ = rig.storedLogins(t, "xpid", xpid.String())
			require.Equal(t, tc.stored, n)
		})
	}
}

// A login socket that brings a token and names a login that it is not given is closed, as one without a token is.
func TestTokenSocketThatIsRefusedIsClosed(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	unknown := uuid.Must(uuid.NewV1())
	for _, request := range []evr.Message{
		profileRequest(unknown, xpid),
		findRequest(unknown, xpid),
	} {
		socket := rig.openSocketAs(t, "a token", "")
		socket.send(t, request)
		require.Zero(t, socket.answer(t), "%T was answered", request)
		require.Equal(t, "unknown", rig.lastRestore())
	}

	// Given back, its requests are served.
	loginID, _ := rig.openSocketAs(t, "a token", "").logIn(t, xpid, loginProfileJSON(questBuild))
	rig = rig.restart(t)
	socket := rig.openSocketAs(t, "a token", "")
	socket.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, socket.answer(t))

	// A login that has its login socket is not given to another one.
	second := rig.openSocketAs(t, "a token", "")
	second.send(t, profileRequest(loginID, xpid))
	require.Zero(t, second.answer(t))
	socket.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, socket.answer(t))
}

// Once the token of a login has expired, the login is given back to whoever could log in without that token: a socket that
// brings a newer one or the password, and any socket if the account has no password. The game's matching socket brings
// nothing. If it speaks first it is refused, and the login is there for the login socket all the same.
func TestLoginOutlivesItsFirstToken(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	for _, tc := range []struct {
		brings      string // the login socket, after the restart
		hasPassword bool   // the account
		givenBack   bool
	}{
		{"a token", true, true},
		{"a password", true, true},
		{"nothing", false, true},
		{"nothing", true, false},
	} {
		t.Run(fmt.Sprintf("the login socket brings %s, the account has a password: %t", tc.brings, tc.hasPassword), func(t *testing.T) {
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			password := ""
			if tc.hasPassword {
				password = rig.setPassword(t, "correct-horse")
			}
			loginID, _ := rig.openSocketAs(t, "a token", "").logIn(t, xpid, loginProfileJSON(questBuild, evrQuestDeclaration))
			_, err := rig.nk.db.Exec("UPDATE storage SET value = jsonb_set(value, '{token_expiry}', to_jsonb($2::bigint)) WHERE collection = 'StoredLogins' AND value->>'xpid' = $1",
				xpid.String(), time.Now().Add(-time.Second).Unix())
			require.NoError(t, err)
			rig = rig.restart(t)

			if tc.hasPassword {
				matching := rig.openSocket(t)
				matching.send(t, findRequest(loginID, xpid))
				require.Zero(t, matching.answer(t), "the matching socket was given it")
				require.Equal(t, "token", rig.lastRestore())
			}
			login := rig.openSocketAs(t, tc.brings, password)
			login.send(t, profileRequest(loginID, xpid))
			if !tc.givenBack {
				require.Zero(t, login.answer(t))
				require.Equal(t, "token", rig.lastRestore())
				return
			}
			require.Equal(t, answerProfile, login.answer(t), rig.lastRestore())
			matching := rig.openSocket(t)
			matching.send(t, findRequest(loginID, xpid))
			require.Equal(t, answerFindRefused, matching.answer(t), "the matching socket of the login that came back")
		})
	}
}
