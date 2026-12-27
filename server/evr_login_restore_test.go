package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// loginSession is the session that holds a login, by the id its game names it by, nil for none.
func (r *registrationRig) loginSession(loginID uuid.UUID) *sessionWS {
	if holder := sessionHolding(r.tracker, StreamLabelRestoredLogin, loginID); !holder.IsNil() {
		loginID = holder
	}
	session, _ := r.nk.sessionRegistry.Get(loginID).(*sessionWS)
	return session
}

func (r *registrationRig) lastRestore() string {
	return r.metrics.tagsFor("login_restore")["result"]
}

// anotherPlayer is one more member of the rig's guild.
func (r *registrationRig) anotherPlayer(t *testing.T) uuid.UUID {
	t.Helper()
	player := uuid.Must(uuid.NewV4())
	InsertUser(t, r.nk.db, player)
	for _, edge := range [][2]uuid.UUID{{r.guild, player}, {player, r.guild}} {
		_, err := r.nk.db.Exec("INSERT INTO group_edge (source_id, position, destination_id, state) VALUES ($1, $2, $3, 2)", edge[0], time.Now().UnixNano(), edge[1])
		require.NoError(t, err)
	}
	return player
}

func loginParams(t *testing.T, session *sessionWS) *SessionParameters {
	t.Helper()
	require.NotNil(t, session, "nobody holds the login")
	params, ok := LoadParams(session.Context())
	require.True(t, ok)
	return params
}

// loginField is a field of the session parameters in a form that two logins can be compared in.
func loginField(t *testing.T, params *SessionParameters, i int) any {
	t.Helper()
	field := reflect.ValueOf(params).Elem().Field(i)
	value := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface()
	asJSON := func(v any) string {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		return string(data)
	}
	switch v := value.(type) {
	case *EVRProfile:
		account := proto.Clone(v.account).(*api.Account)
		account.User.UpdateTime = nil // the login itself writes the account
		return asJSON(v) + asJSON(account)
	case *atomic.Pointer[EarlyQuitPlayerState]:
		return asJSON(v.Load())
	case *atomic.Pointer[LatencyHistory]:
		return asJSON(v.Load())
	case *atomic.Pointer[UnreachableServers]:
		return asJSON(v.Load())
	case map[string]*GuildGroup:
		return asJSON(v)
	}
	return value
}

// requireSameLogin compares everything a login holds. A field that is added to the session parameters is compared too,
// until it is named here as one that a restart may cost.
func requireSameLogin(t *testing.T, want, got *SessionParameters) {
	t.Helper()
	compared := 0
	for i := range reflect.TypeFor[SessionParameters]().NumField() {
		name := reflect.TypeFor[SessionParameters]().Field(i).Name
		switch name {
		case "loginSession", "lobbySession", "serverSession": // sockets; the tests look at them by their role
		case "sessionDurationOnce", "snsPartyCloseOnce", "MatchLifecycle": // what this process has done for the session
		case "loginKey": // the payload below, when it has been given back
			require.Same(t, got.loginPayload, got.loginKey.Load())
		case "loginPayload":
			require.Equal(t, keptLoginProfile(want.loginPayload), got.loginPayload)
			compared++
		default:
			require.Equal(t, loginField(t, want, i), loginField(t, got, i), name)
			compared++
		}
	}
	require.Greater(t, compared, 35)
}

// streamsOf are the streams a session is tracked on, with its own id, its user's and its login's by those names.
func (r *registrationRig) streamsOf(session *sessionWS, loginID uuid.UUID) []string {
	tracker := r.tracker.(*LocalTracker)
	tracker.RLock()
	defer tracker.RUnlock()
	streams := []string{}
	for p := range tracker.presencesBySession[session.id] {
		subject := p.Stream.Subject.String()
		switch p.Stream.Subject {
		case session.userID:
			subject = "user"
		case session.id:
			subject = "session"
		case loginID:
			subject = "login"
		}
		streams = append(streams, fmt.Sprintf("%d %s %s", p.Stream.Mode, cmp.Or(p.Stream.Label, "-"), subject))
	}
	slices.Sort(streams)
	return streams
}

// What a login holds after a restart, on the login socket and on the matching socket, is what it held before, whichever
// of the two sockets named it first.
func TestRestoredLoginHoldsWhatItHeld(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	clients := []struct{ name, profile string }{
		{"stock game on Quest", loginProfileJSON(questBuild)},
		{"EVR-Runtime on PC, with plugins", loginProfileJSON(pcBuild, strings.Replace(evrPCDeclaration, `"social":1`,
			`"social":1,"plugins":[{"name":"party","file":"evr_party.dll","enabled":true,"loaded":true,"ver":"0.2.0","api":3,"caps":5},{"name":"x","file":"x.dll","enabled":true,"required":true,"error":"no"}]`, 1))},
	}
	for _, c := range clients {
		for _, first := range []string{"login socket", "matching socket"} {
			t.Run(c.name+", "+first+" first", func(t *testing.T) {
				rig := newRegistrationRig(t, zap.NewNop())
				xpid := rig.linkedHeadset(t)
				// An account's first login writes its profile and later ones read it, so the login to compare is the second.
				loginSocket := rig.openSocket(t)
				loginID, _ := loginSocket.logIn(t, xpid, c.profile)
				require.NoError(t, loginSocket.conn.Close())
				require.Eventually(t, func() bool { return rig.loginSession(loginID) == nil }, 5*time.Second, 10*time.Millisecond)
				url := rig.url
				rig.url += "&features=save_loadout,zz&disable_encryption=true&disable_mac=true" // the login socket's own address
				loginSocket = rig.openSocket(t)
				loginID, _ = loginSocket.logIn(t, xpid, c.profile)
				rig.url = url
				matching := rig.openSocket(t)
				matching.send(t, findRequest(loginID, xpid))
				require.Equal(t, answerFindRefused, matching.answer(t))

				before := rig.loginSession(loginID)
				held := loginParams(t, before)
				require.Equal(t, []string{"save_loadout", "zz"}, held.supportedFeatures)
				require.True(t, held.disableEncryption && held.disableMAC)
				require.Same(t, before, held.loginSession)
				require.NotSame(t, before, held.lobbySession)
				require.Empty(t, rig.streamsOf(held.lobbySession, loginID))
				streams := rig.streamsOf(before, uuid.Nil)
				require.Len(t, streams, 4)

				rig = rig.restart(t)
				rig.url += "&features=save_loadout,zz&disable_encryption=true&disable_mac=true"
				loginSocket = rig.openSocket(t)
				rig.url = strings.Split(rig.url, "&features")[0]
				matching = rig.openSocket(t)
				if first == "login socket" {
					loginSocket.send(t, profileRequest(loginID, xpid))
					require.Equal(t, answerProfile, loginSocket.answer(t))
				}
				matching.send(t, findRequest(loginID, xpid))
				require.Equal(t, answerFindRefused, matching.answer(t))
				require.Equal(t, "restored", rig.lastRestore())
				if first == "matching socket" {
					// Until the login socket says whose it is, the matching socket is the login: a client on one connection.
					alone := rig.loginSession(loginID)
					got := loginParams(t, alone)
					require.Same(t, alone, got.loginSession)
					require.Same(t, alone, got.lobbySession)
					require.True(t, alone.statusTracked.Load())
					got.urlParameters = held.urlParameters // its own address
					requireSameLogin(t, held, got)

					loginSocket.send(t, remoteLog(xpid))
					loginSocket.send(t, profileRequest(loginID, xpid))
					require.Equal(t, answerProfile, loginSocket.answer(t))
					require.Equal(t, "login_socket", rig.lastRestore())
					require.False(t, alone.statusTracked.Load())
				}

				after := rig.loginSession(loginID)
				got := loginParams(t, after)
				requireSameLogin(t, held, got)
				require.Same(t, after, got.loginSession)
				require.NotNil(t, got.lobbySession)
				require.NotSame(t, after, got.lobbySession)
				require.Same(t, got, loginParams(t, got.lobbySession), "the two sockets share what the login holds")
				require.True(t, after.statusTracked.Load())
				require.Equal(t, rig.host, after.UserID())
				require.Equal(t, before.Username(), after.Username())
				require.Equal(t, rig.host, got.lobbySession.UserID())
				require.Equal(t, before.Username(), got.lobbySession.Username())
				want := append(slices.Clone(streams), fmt.Sprintf("%d %s login", StreamModeService, StreamLabelRestoredLogin))
				slices.Sort(want)
				require.Equal(t, want, rig.streamsOf(after, loginID))
				require.Empty(t, rig.streamsOf(got.lobbySession, loginID))

				// The matching socket ends with the login socket, as it always did.
				require.NoError(t, loginSocket.conn.Close())
				require.Zero(t, matching.answer(t))
				require.Eventually(t, func() bool { return rig.loginSession(loginID) == nil }, 5*time.Second, 10*time.Millisecond)
			})
		}
	}
}

// The two sockets of a game come back together and name the login at the same moment: it is given back once.
func TestBothSocketsNameTheLoginAtOnce(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	const games = 12
	xpids, loginIDs := make([]evr.EvrId, games), make([]uuid.UUID, games)
	for i := range games {
		xpids[i] = rig.headsetOf(t, rig.anotherPlayer(t))
		loginIDs[i], _ = rig.openSocket(t).logIn(t, xpids[i], loginProfileJSON(questBuild))
	}
	rig = rig.restart(t)
	answers := make([][2]evr.Symbol, games)
	var wg sync.WaitGroup
	for i := range games {
		login, matching := rig.openSocket(t), rig.openSocket(t)
		wg.Add(2)
		go func() {
			defer wg.Done()
			login.send(t, profileRequest(loginIDs[i], xpids[i]))
			answers[i][0] = login.answer(t)
		}()
		go func() {
			defer wg.Done()
			matching.send(t, findRequest(loginIDs[i], xpids[i]))
			answers[i][1] = matching.answer(t)
		}()
	}
	wg.Wait()
	for i := range games {
		require.Equal(t, [2]evr.Symbol{answerProfile, answerFindRefused}, answers[i], "game %d", i)
		params := loginParams(t, rig.loginSession(loginIDs[i]))
		require.NotSame(t, params.loginSession, params.lobbySession)
	}
	// Each login once, and for each that its matching socket was first with, one more line for its login socket.
	require.GreaterOrEqual(t, rig.metrics.count("login_restore"), int64(games))
	require.LessOrEqual(t, rig.metrics.count("login_restore"), int64(2*games))
}

// Players do not wait for each other's logins, with Discord ids as little as with Oculus ids.
func TestRestoresSpreadOverTheLocks(t *testing.T) {
	for name, id := range map[string]func(i uint64) uint64{
		"Discord ids": func(i uint64) uint64 { return (1_000_000_000_000/4 + i*86_400_123) << 22 },
		"Oculus ids":  func(i uint64) uint64 { return 3_000_000_000_000_000 + i*7_919 },
	} {
		held := map[uint8]int{}
		for i := range uint64(3000) {
			held[loginRestoreLock(id(i))]++
		}
		require.Len(t, held, 256, name)
		for lock, n := range held {
			require.Less(t, n, 40, "%s: lock %d", name, lock)
		}
	}
}

// Whoever may not have a login back gets what every socket got that named an unknown login: it is closed without a word,
// on the login socket as on the matching socket, and is nobody's. The request that never closed a socket still does not.
func TestLoginIsNotGivenBack(t *testing.T) {
	stranger := uuid.Must(uuid.NewV4())
	exec := func(t *testing.T, r *registrationRig, query string, args ...any) {
		result, err := r.nk.db.Exec(query, args...)
		require.NoError(t, err)
		n, err := result.RowsAffected()
		require.NoError(t, err)
		require.NotZero(t, n, query)
	}
	tests := []struct {
		name     string
		settings ServiceSettingsData // after the restart, beside the switch
		off      bool                // the switch
		change   func(t *testing.T, r *registrationRig, xpid evr.EvrId)
		names    func(loginID uuid.UUID, xpid evr.EvrId) (uuid.UUID, evr.EvrId) // what the game names, if not its own
		headers  []string
		reason   string // "" when nothing is looked up
		gone     bool   // the stored login is deleted: the next request that names it names an unknown one
	}{
		{name: "an id that never existed", reason: "unknown",
			names: func(_ uuid.UUID, xpid evr.EvrId) (uuid.UUID, evr.EvrId) { return uuid.Must(uuid.NewV1()), xpid }},
		{name: "another device", reason: "unknown",
			names: func(id uuid.UUID, _ evr.EvrId) (uuid.UUID, evr.EvrId) { return id, loginTestXPID() }},
		{name: "too old", reason: "expired", change: func(t *testing.T, r *registrationRig, xpid evr.EvrId) {
			exec(t, r, `UPDATE storage SET value = jsonb_set(value, '{create_time}', to_jsonb((now() - interval '24 hours 1 minute')::timestamptz)) WHERE collection = $1 AND value->>'xpid' = $2`,
				StoredLoginCollection, xpid.String())
		}},
		{name: "older than the setting", reason: "expired", settings: ServiceSettingsData{RestoreLoginSessionsHours: 2}, change: func(t *testing.T, r *registrationRig, xpid evr.EvrId) {
			exec(t, r, `UPDATE storage SET value = jsonb_set(value, '{create_time}', to_jsonb((now() - interval '3 hours')::timestamptz)) WHERE collection = $1 AND value->>'xpid' = $2`,
				StoredLoginCollection, xpid.String())
		}},
		{name: "the account was disabled", reason: "login_refused", gone: true, change: func(t *testing.T, r *registrationRig, _ evr.EvrId) {
			exec(t, r, "UPDATE users SET disable_time = now() WHERE id = $1", r.host)
		}},
		{name: "the headset was unlinked", reason: "account", gone: true, change: func(t *testing.T, r *registrationRig, xpid evr.EvrId) {
			exec(t, r, "DELETE FROM user_device WHERE id = $1", xpid.String())
		}},
		{name: "the headset was linked to another account", reason: "account", gone: true, change: func(t *testing.T, r *registrationRig, xpid evr.EvrId) {
			InsertUser(t, r.nk.db, stranger)
			exec(t, r, "UPDATE user_device SET user_id = $1 WHERE id = $2", stranger, xpid.String())
		}},
		{name: "the account got a password", reason: "password", gone: true, change: func(t *testing.T, r *registrationRig, _ evr.EvrId) {
			exec(t, r, "UPDATE users SET email = $2, password = 'x' WHERE id = $1", r.host, r.host.String()+"@example.com")
		}},
		{name: "logins are off, with a message", settings: ServiceSettingsData{DisableLoginMessage: "Back at noon."}, reason: "logins_disabled"},
		{name: "an address the player has not authorized", headers: []string{"CF-Connecting-IP", "198.51.100.7"}, reason: "address"},
		{name: "the switch is off", off: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
			if tc.change != nil {
				tc.change(t, rig, xpid)
			}
			rig = rig.restart(t)
			tc.settings.RestoreLoginSessions = !tc.off
			ServiceSettingsUpdate(&tc.settings)
			if tc.names != nil {
				loginID, xpid = tc.names(loginID, xpid)
			}
			reason := tc.reason
			for _, request := range []evr.Message{
				profileRequest(loginID, xpid),
				findRequest(loginID, xpid),
				&evr.GenericMessage{Session: loginID, AcctId: xpid.AccountId, MessageType: evr.ToSymbol("ovr_social_member_data")},
			} {
				socket := rig.openSocket(t, tc.headers...)
				before := rig.metrics.count("login_restore")
				socket.send(t, request)
				require.Zero(t, socket.answer(t), "%T was answered", request)
				require.Nil(t, rig.loginSession(loginID))
				if tc.reason == "" {
					require.Equal(t, before, rig.metrics.count("login_restore"))
				} else {
					require.Equal(t, before+1, rig.metrics.count("login_restore"))
					require.Equal(t, reason, rig.lastRestore())
				}
				if tc.gone {
					reason = "unknown"
				}
			}

			// UpdateClientProfile names the login too, but a socket without one was never closed for it.
			socket := rig.openSocket(t, tc.headers...)
			socket.send(t, &evr.UpdateClientProfile{LoginSessionID: loginID, XPID: xpid})
			require.NoError(t, socket.conn.SetReadDeadline(time.Now().Add(20*time.Second)))
			_, data, err := socket.conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, unrequireBytes, data)
			require.Nil(t, rig.loginSession(loginID))
		})
	}
}

// A login that does not get its turn in time is answered as an unknown one and stays stored: the game that names it again
// gets it, as soon as there is a turn for it.
func TestRestoreThatGetsNoTurn(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	rig = rig.restart(t)
	rig.evr.loginRestoreWait = 100 * time.Millisecond
	for range maxLoginRestores {
		rig.evr.loginRestoreSem <- struct{}{}
	}
	for _, request := range []evr.Message{profileRequest(loginID, xpid), findRequest(loginID, xpid)} {
		socket := rig.openSocket(t)
		socket.send(t, request)
		require.Zero(t, socket.answer(t), "%T was answered", request)
		require.Equal(t, "busy", rig.lastRestore())
		require.Nil(t, rig.loginSession(loginID))
	}

	rig.evr.loginRestoreWait = 10 * time.Second
	time.AfterFunc(200*time.Millisecond, func() { <-rig.evr.loginRestoreSem })
	socket := rig.openSocket(t)
	socket.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, socket.answer(t))
	require.Equal(t, "restored", rig.lastRestore())
	require.Len(t, rig.evr.loginRestoreSem, maxLoginRestores-1, "it did not give its turn back")
}

// Nobody reads a socket while it waits for its turn. One whose login comes back only after its read deadline is not cut off
// then: neither the socket that was given the login, nor the game's other one, which waited for the first.
func TestSocketsOutliveTheirWait(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	rig = rig.restart(t)
	rig.evr.config.GetSocket().PongWaitMs = 1500 // the read deadline, from a socket's opening or its last pong on
	for range maxLoginRestores {
		rig.evr.loginRestoreSem <- struct{}{}
	}
	login, matching := rig.openSocket(t), rig.openSocket(t)
	login.send(t, profileRequest(loginID, xpid))
	time.Sleep(200 * time.Millisecond) // it has the device's lock, and waits for a turn
	matching.send(t, findRequest(loginID, xpid))
	time.Sleep(1600 * time.Millisecond)
	<-rig.evr.loginRestoreSem

	require.Equal(t, answerProfile, login.answer(t))
	require.Equal(t, answerFindRefused, matching.answer(t))
	login.send(t, &evr.OtherUserProfileRequest{EvrId: xpid})
	require.Equal(t, answerOtherProfile, login.answer(t), "the login socket was cut off after its login came back")
	matching.send(t, findRequest(loginID, xpid))
	require.Equal(t, answerFindRefused, matching.answer(t), "the matching socket was cut off after the login came back")
}

// What anyone can know of a player is not their login: a socket that names their user id, or the id their device is
// tracked by, for a login is closed, with the player logged in, restarted, and restored on either socket.
func TestPublicIDsAreNoLogins(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	requireNoLogin := func(when string) {
		t.Helper()
		for _, id := range []uuid.UUID{rig.host, xpid.UUID()} {
			for _, request := range []evr.Message{findRequest(id, xpid), profileRequest(id, xpid)} {
				socket := rig.openSocket(t)
				socket.send(t, request)
				require.Zero(t, socket.answer(t), "%s: %T was answered", when, request)
			}
		}
	}
	requireNoLogin("logged in")
	rig = rig.restart(t)
	requireNoLogin("restarted")
	matching := rig.openSocket(t)
	matching.send(t, findRequest(loginID, xpid))
	require.Equal(t, answerFindRefused, matching.answer(t))
	requireNoLogin("given back to the matching socket")
	login := rig.openSocket(t)
	login.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, login.answer(t))
	requireNoLogin("given back to both")
}

// A stored login goes with the proof its login gave.
func TestLoginIsGivenBackToWhoeverMayLogIn(t *testing.T) {
	const elsewhere = "198.51.100.7"
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	ctx := context.Background()

	t.Run("from another address that the player has authorized", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		history := NewLoginHistory(rig.host.String())
		require.NoError(t, StorableRead(ctx, rig.nk, rig.host.String(), history, true))
		history.Update(xpid, elsewhere, loginParams(t, rig.loginSession(loginID)).loginPayload, true)
		require.NoError(t, StorableWrite(ctx, rig.nk, rig.host.String(), history))
		rig = rig.restart(t)
		socket := rig.openSocket(t, "CF-Connecting-IP", elsewhere)
		socket.send(t, profileRequest(loginID, xpid))
		require.Equal(t, answerProfile, socket.answer(t), rig.lastRestore())
	})

	// A player who logs in with a token (EVR-Runtime sends it on the login connection only) on an account with a password.
	t.Run("a login that came with a token", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		_, err := rig.nk.db.Exec("UPDATE users SET email = $2, password = 'x' WHERE id = $1", rig.host, rig.host.String()+"@example.com")
		require.NoError(t, err)
		token := []string{"Authorization", "Bearer " + rig.token}
		loginID, _ := rig.openSocket(t, token...).logIn(t, xpid, loginProfileJSON(questBuild, evrQuestDeclaration))
		rig = rig.restart(t)

		away := rig.openSocket(t, "CF-Connecting-IP", elsewhere)
		away.send(t, findRequest(loginID, xpid))
		require.Zero(t, away.answer(t), "the login's matching socket, but not from its address")
		require.Equal(t, "address", rig.lastRestore())

		matching := rig.openSocket(t)
		matching.send(t, findRequest(loginID, xpid))
		require.Equal(t, answerFindRefused, matching.answer(t))
		alone := rig.loginSession(loginID)
		require.NotNil(t, alone)

		// Only a socket with the token is its login socket.
		pretender := rig.openSocket(t)
		pretender.send(t, remoteLog(xpid))
		pretender.send(t, profileRequest(loginID, xpid))
		require.Zero(t, pretender.answer(t))
		require.Equal(t, "login_socket_refused", rig.lastRestore())
		require.Same(t, alone, rig.loginSession(loginID))

		login := rig.openSocket(t, token...)
		login.send(t, remoteLog(xpid))
		login.send(t, profileRequest(loginID, xpid))
		require.Equal(t, answerProfile, login.answer(t))
		require.NotSame(t, alone, rig.loginSession(loginID))
	})

	// A fresh login lets a suspended player in and tells the lobby service. So does this one, with today's suspensions.
	t.Run("suspended since", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		require.Empty(t, loginParams(t, rig.loginSession(loginID)).gameModeSuspensionsByGroupID)
		journal := NewGuildEnforcementJournal(rig.host.String())
		journal.AddRecord(rig.guild.String(), rig.host.String(), "1", "notice", "notes", false, false, time.Hour)
		require.NoError(t, SyncJournalAndProfile(ctx, rig.nk, rig.host.String(), journal))
		rig = rig.restart(t)
		socket := rig.openSocket(t)
		socket.send(t, profileRequest(loginID, xpid))
		require.Equal(t, answerProfile, socket.answer(t))
		require.Contains(t, loginParams(t, rig.loginSession(loginID)).gameModeSuspensionsByGroupID, rig.guild.String())
	})

	// The backend never stopped, only the sockets were cut, as when the proxy before it is replaced.
	t.Run("after a cut without a restart", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		socket := rig.openSocket(t)
		loginID, _ := socket.logIn(t, xpid, loginProfileJSON(questBuild))
		require.NoError(t, socket.conn.Close())
		require.Eventually(t, func() bool { return rig.loginSession(loginID) == nil }, 5*time.Second, 10*time.Millisecond)
		socket = rig.openSocket(t)
		socket.send(t, profileRequest(loginID, xpid))
		require.Equal(t, answerProfile, socket.answer(t))
	})
}

// A moderator's disconnect puts a player out until their game logs in again, stored login or not; before a restart, and
// on a login that was given back after one.
func TestModeratorsDisconnectEndsTheStoredLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted %t", restarted), func(t *testing.T) {
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			socket := rig.openSocket(t)
			loginID, _ := socket.logIn(t, xpid, loginProfileJSON(questBuild))
			if restarted {
				rig = rig.restart(t)
				socket = rig.openSocket(t)
				socket.send(t, profileRequest(loginID, xpid))
				require.Equal(t, answerProfile, socket.answer(t))
			}
			ctx, cancel := context.WithCancel(context.Background())
			n, err := DisconnectUserID(ctx, rig.nk, rig.host.String(), false, true, false)
			cancel() // the request that asked for it is over
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Zero(t, socket.answer(t))
			socket = rig.openSocket(t)
			socket.send(t, profileRequest(loginID, xpid))
			require.Zero(t, socket.answer(t))
			require.Equal(t, "unknown", rig.lastRestore())
		})
	}
}

// What is stored for a login: one object of its device, that no client can read, without the login's id and the player's
// tokens.
func TestStoredLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	ctx, logger := context.Background(), zap.NewNop()
	rig := newRegistrationRig(t, logger)
	rows := func(where string, args ...any) (n int) {
		require.NoError(t, rig.nk.db.QueryRow("SELECT count(*) FROM storage WHERE collection = '"+StoredLoginCollection+"' AND "+where, args...).Scan(&n))
		return n
	}
	profile := strings.NewReplacer(`"access_token":""`, `"access_token":"secret-token"`, `"nonce":""`, `"nonce":"secret-nonce"`).Replace(loginProfileJSON(questBuild, evrQuestDeclaration))
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, profile)
	session := rig.loginSession(loginID)
	key := xpid.String()

	require.Equal(t, 1, rows("value->>'xpid' = $1", xpid.String()))
	objects, err := StorageReadObjects(ctx, logger, rig.nk.db, uuid.Nil, []*api.ReadStorageObjectId{{Collection: StoredLoginCollection, Key: key, UserId: SystemUserID}})
	require.NoError(t, err)
	require.Len(t, objects.Objects, 1)
	object := objects.Objects[0]
	require.Zero(t, object.PermissionRead)
	require.Zero(t, object.PermissionWrite)
	stored := strings.ToLower(object.Key + object.Value)
	for _, secret := range []string{loginID.String(), strings.ReplaceAll(loginID.String(), "-", ""), "secret-token", "secret-nonce", rig.key} {
		require.NotContains(t, stored, strings.ToLower(secret))
	}
	require.Equal(t, "secret-token", loginParams(t, session).loginPayload.AccessToken, "the login itself keeps what its game sent")
	t.Logf("a stored login is %d bytes for this client", len(object.Value))

	// The player themselves, through what a client can call.
	caller := rig.host
	for _, owner := range []*uuid.UUID{nil, &uuid.Nil, &caller} {
		list, _, err := StorageListObjects(ctx, logger, rig.nk.db, caller, owner, StoredLoginCollection, 100, "")
		require.NoError(t, err)
		require.Empty(t, list.Objects)
	}
	for _, owner := range []string{"", SystemUserID, caller.String()} {
		objects, err := StorageReadObjects(ctx, logger, rig.nk.db, caller, []*api.ReadStorageObjectId{{Collection: StoredLoginCollection, Key: key, UserId: owner}})
		require.NoError(t, err)
		require.Empty(t, objects.Objects)
	}

	// Pruned once it is too old, with the switch on as with the switch off.
	for _, on := range []bool{true, false} {
		ServiceSettingsUpdate(&ServiceSettingsData{RestoreLoginSessions: on})
		old := uuid.Must(uuid.NewV4()).String()
		_, err = rig.nk.db.Exec("INSERT INTO storage (collection, key, user_id, value, version, read, write, create_time, update_time) VALUES ($1, $2, $3, '{}', 'v', 0, 0, now() - interval '25 hours', now() - interval '25 hours')",
			StoredLoginCollection, old, SystemUserID)
		require.NoError(t, err)
		prune, stop := context.WithCancel(ctx)
		rig.evr.startStoredLoginPrune(prune)
		require.Eventually(t, func() bool { return rows("key = $1", old) == 0 }, 5*time.Second, 10*time.Millisecond, "on: %t", on)
		stop()
		require.Equal(t, 1, rows("key = $1", key), "a login of today")
	}
}

// What a login costs to give back, beside what it costs to log in, on this machine.
func TestRestoredLoginTime(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	const n = 25
	xpids, loginIDs := make([]evr.EvrId, n), make([]uuid.UUID, n)
	start := time.Now()
	for i := range n {
		xpids[i] = rig.headsetOf(t, rig.anotherPlayer(t))
		loginIDs[i], _ = rig.openSocket(t).logIn(t, xpids[i], loginProfileJSON(questBuild))
	}
	logIn := time.Since(start) / n
	rig = rig.restart(t)
	start = time.Now()
	for i := range n {
		socket := rig.openSocket(t)
		socket.send(t, profileRequest(loginIDs[i], xpids[i]))
		require.Equal(t, answerProfile, socket.answer(t))
	}
	t.Logf("a login: %s; a login given back, with the answer to the request that named it: %s", logIn, time.Since(start)/n)
}

// The switch and the age as a running service gets them, from the stored settings and from the service/settings RPC. A
// record that does not name the switch leaves it off: an older build drops the key when it saves the settings.
func TestRestoreLoginSettings(t *testing.T) {
	prevSettings, prevSignal := serviceSettings.Load(), serviceSettingsLoaded
	t.Cleanup(func() { serviceSettings.Store(prevSettings); serviceSettingsLoaded = prevSignal })
	serviceSettings.Store(nil)
	serviceSettingsLoaded = newSettingsLoadedSignal()

	ctx, logger, nk := context.Background(), NewRuntimeGoLogger(zap.NewNop()), newOCCTestNakamaModule()
	requireSettings := func(restores bool, age time.Duration) {
		t.Helper()
		_, err := ServiceSettingsLoad(ctx, logger, nk)
		require.NoError(t, err)
		require.Equal(t, restores, ServiceSettings().RestoreLoginSessions)
		require.Equal(t, age, ServiceSettings().StoredLoginAge())
	}
	nk.seedObject(SystemUserID, ServiceSettingsStorageCollection, ServiceSettingStorageKey, `{"link_instructions":"Type /link"}`)
	requireSettings(false, 24*time.Hour)
	requireSettings(false, 24*time.Hour) // what the first load wrote back

	current, err := ServiceSettingsRPC(ctx, logger, nil, nk, "")
	require.NoError(t, err)
	require.Contains(t, current, `"restore_login_sessions": false`)
	edited := strings.Replace(current, `"restore_login_sessions": false`, `"restore_login_sessions": true`, 1)
	edited = strings.Replace(edited, `"restore_login_sessions_hours": 0`, `"restore_login_sessions_hours": 6`, 1)
	_, err = ServiceSettingsRPC(ctx, logger, nil, nk, edited)
	require.NoError(t, err)
	requireSettings(true, 6*time.Hour)

	const outOfRange = "restore_login_sessions_hours must be between 0 and 168"
	for hours, ok := range map[int]bool{-1: false, 0: true, 168: true, 169: false} {
		errs := validateServiceSettings(&ServiceSettingsData{RestoreLoginSessionsHours: hours})
		require.Equal(t, !ok, slices.Contains(errs, outOfRange), "%d hours", hours)
	}
}
