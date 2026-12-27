package server

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// These tests log in over a real socket, as a game does, with accounts that have a password and accounts that have none.

// loginPlayer is an account of the rig's backend with what a login goes by.
type loginPlayer struct {
	id       uuid.UUID
	name     string
	discord  string
	password string // "" for none
	headset  evr.EvrId
}

// player makes an account in the rig's guild.
func (r *registrationRig) player(t *testing.T, password string) *loginPlayer {
	t.Helper()
	id := uuid.Must(uuid.NewV4())
	InsertUser(t, r.nk.db, id)
	for _, edge := range [][2]uuid.UUID{{id, r.guild}, {r.guild, id}} {
		_, err := r.nk.db.Exec("INSERT INTO group_edge (source_id, position, update_time, destination_id, state) VALUES ($1, $2, now(), $3, 2)",
			edge[0], time.Now().UnixNano(), edge[1])
		require.NoError(t, err)
	}
	return r.equip(t, id, password)
}

// equip gives an account a short name, a Discord ID, a linked headset and, unless it is "", a password.
func (r *registrationRig) equip(t *testing.T, id uuid.UUID, password string) *loginPlayer {
	t.Helper()
	p := &loginPlayer{id: id, password: password, headset: loginTestXPID(),
		name:    "player" + strconv.FormatUint(100_000_000+rand.Uint64N(900_000_000), 10),
		discord: strconv.FormatUint(100_000_000_000_000_000+rand.Uint64N(900_000_000_000_000_000), 10)}
	_, err := r.nk.db.Exec("UPDATE users SET username = $2, custom_id = $3 WHERE id = $1", id, p.name, p.discord)
	require.NoError(t, err)
	_, err = r.nk.db.Exec("INSERT INTO user_device (id, user_id) VALUES ($1, $2)", p.headset.String(), id)
	require.NoError(t, err)
	if password != "" {
		require.NoError(t, LinkEmail(context.Background(), zap.NewNop(), r.nk.db, id, id.String()+"@null.example.com", password))
	}
	return p
}

// address is what a player or a host adds to the service's address in the game's config.json.
func (p *loginPlayer) address(password string) url.Values {
	return url.Values{"discord_id": {p.discord}, "password": {password}}
}

// dialGame opens a game's login socket with the server key, or a session token in its place, and what the address adds.
func (r *registrationRig) dialGame(t *testing.T, p *loginPlayer, key string, address url.Values) *websocket.Conn {
	t.Helper()
	// The name keeps the login from asking Discord, which this backend does not have, for the player's nickname.
	conn, _, err := websocket.DefaultDialer.Dial(r.url+"&ign="+p.name+"&"+address.Encode(), http.Header{"Authorization": {"Bearer " + key}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The ways in which a login socket has its user before the login that counts.
const (
	byPassword     = "a password"
	byToken        = "a session token"
	byEarlierLogin = "an earlier login"
)

// signedIn opens a login socket whose user is this player.
func (r *registrationRig) signedIn(t *testing.T, p *loginPlayer, by string) *websocket.Conn {
	t.Helper()
	switch by {
	case byPassword:
		return r.dialGame(t, p, r.key, p.address(p.password))
	case byToken:
		token, _ := generateTokenWithExpiry(r.nk.config.GetSession().EncryptionKey, uuid.Must(uuid.NewV4()).String(), time.Now().Unix(),
			p.id.String(), p.name, nil, time.Now().Add(time.Hour).Unix())
		return r.dialGame(t, p, token, nil)
	case byEarlierLogin:
		require.Empty(t, p.password, "the headset alone logs in only an account without a password")
		conn := r.dialGame(t, p, r.key, nil)
		require.Equal(t, p.id, r.loggedIn(t, logIn(t, conn, p.headset)))
		return conn
	}
	t.Fatalf("no way in by %s", by)
	return nil
}

// logIn sends a login with this headset over an open socket and returns the answer to it, the success or the failure.
func logIn(t *testing.T, conn *websocket.Conn, headset evr.EvrId) evr.Message {
	t.Helper()
	return logInWith(t, conn, headset, loginProfileJSON(pcBuild))
}

// logInWith is logIn for a game that says this of itself.
func logInWith(t *testing.T, conn *websocket.Conn, headset evr.EvrId, profile string) evr.Message {
	t.Helper()
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, loginFrame(t, headset, profile)))
	for {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
		_, data, err := conn.ReadMessage()
		require.NoError(t, err)
		msgs, err := evr.ParsePacket(data)
		require.NoError(t, err)
		for _, m := range msgs {
			switch m.(type) {
			case *evr.LoginSuccess, *evr.LoginFailure:
				return m
			}
		}
	}
}

// loggedIn is whose account the socket of a successful login is.
func (r *registrationRig) loggedIn(t *testing.T, answer evr.Message) uuid.UUID {
	t.Helper()
	require.IsType(t, &evr.LoginSuccess{}, answer, "%v", answer)
	session := r.nk.sessionRegistry.Get(answer.(*evr.LoginSuccess).Session)
	require.NotNil(t, session, "the login's session is not open")
	return session.UserID()
}

// refusal is what a refused player reads, on one line.
func refusal(t *testing.T, answer evr.Message) string {
	t.Helper()
	require.IsType(t, &evr.LoginFailure{}, answer, "%v", answer)
	return strings.Join(strings.Fields(answer.(*evr.LoginFailure).ErrorMessage), " ")
}

// A socket that has its user already gets no other account by that account's headset, whether the account has a password
// or not.
func TestHeadsetOfAnotherAccountIsRefused(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	rig := newRegistrationRig(t, zap.NewNop())

	for account, ownersPassword := range map[string]string{"an account with a password": "owner-password", "an account without a password": ""} {
		for _, by := range []string{byPassword, byToken, byEarlierLogin} {
			t.Run(account+", from a socket signed in by "+by, func(t *testing.T) {
				playersPassword := "player-password"
				if by == byEarlierLogin {
					playersPassword = ""
				}
				owner, player := rig.player(t, ownersPassword), rig.player(t, playersPassword)
				conn := rig.signedIn(t, player, by)

				require.Contains(t, refusal(t, logIn(t, conn, owner.headset)), "device linked to a different account. ("+owner.name+")")
				require.Equal(t, "device_link_mismatch", rig.metrics.tagsFor("session_authenticate")["error"])

				// The socket is still the player's, and the owner's account got no password from it.
				require.Equal(t, player.id, rig.loggedIn(t, logIn(t, conn, player.headset)))
				_, err := AuthenticateUsername(context.Background(), zap.NewNop(), rig.nk.db, owner.name, "player-password")
				require.Error(t, err)
			})
		}
	}
}

// Every way in which a player's own headset logs in stays as it was, and so do the two refusals beside them.
func TestPlayersLogInWithTheirOwnHeadset(t *testing.T) {
	const needsPassword = "session authentication failed: account requires password authentication"
	withServiceSettings(t, &ServiceSettingsData{})
	rig := newRegistrationRig(t, zap.NewNop())

	for _, by := range []string{byPassword, byToken} {
		t.Run("signed in by "+by, func(t *testing.T) {
			player := rig.player(t, "player-password")
			conn := rig.signedIn(t, player, by)
			require.Equal(t, player.id, rig.loggedIn(t, logIn(t, conn, player.headset)))
			require.Equal(t, player.id, rig.loggedIn(t, logIn(t, conn, player.headset)), "the same login again")

			second := loginTestXPID()
			require.Equal(t, player.id, rig.loggedIn(t, logIn(t, rig.signedIn(t, player, by), second)), "a headset nobody has yet")
			var linkedTo uuid.UUID
			require.NoError(t, rig.nk.db.QueryRow("SELECT user_id FROM user_device WHERE id = $1", second.String()).Scan(&linkedTo))
			require.Equal(t, player.id, linkedTo)
		})
	}

	t.Run("no password, from an authorized address", func(t *testing.T) {
		player := rig.player(t, "")
		history := NewLoginHistory(player.id.String())
		require.True(t, history.AuthorizeIP("127.0.0.1"))
		require.NoError(t, StorableWrite(context.Background(), rig.nk, player.id.String(), history))

		conn := rig.dialGame(t, player, rig.key, nil)
		require.Equal(t, player.id, rig.loggedIn(t, logIn(t, conn, player.headset)))
		require.Equal(t, player.id, rig.loggedIn(t, logIn(t, conn, player.headset)), "the same login again")
	})

	t.Run("the first password", func(t *testing.T) {
		player := rig.player(t, "")
		require.Equal(t, player.id, rig.loggedIn(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("first-password")), player.headset)))

		require.Equal(t, player.id, rig.loggedIn(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("first-password")), player.headset)), "with it")
		require.Contains(t, refusal(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("other-password")), player.headset)), needsPassword)
	})

	t.Run("the headset alone, of an account with a password", func(t *testing.T) {
		player := rig.player(t, "player-password")
		require.Contains(t, refusal(t, logIn(t, rig.dialGame(t, player, rig.key, nil), player.headset)), needsPassword)
		require.Contains(t, refusal(t, logIn(t, rig.dialGame(t, player, rig.key, player.address("wrong-password")), player.headset)), needsPassword)
	})
}

// A game server's socket has its host's account by the password in its address. A native server and Echo-RS register on
// it with no login. A server that names its login registers as the account of that login, the host's own.
func TestGameServersRegisterAsTheirHost(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RefuseNEVRGameServers: new(bool)}) // only nevr-runtime names its login
	rig := newRegistrationRig(t, zap.NewNop())
	host := rig.equip(t, rig.host, "host-password")
	lan, address := net.IPv4(192, 168, 1, 5), "&"+host.address(host.password).Encode()

	login := logIn(t, rig.dialGame(t, host, rig.key, host.address(host.password)), host.headset)
	require.Equal(t, host.id, rig.loggedIn(t, login))
	session := login.(*evr.LoginSuccess).Session.String()

	atHostsAddress := *rig
	atHostsAddress.token = rig.key
	t.Run("servers", func(t *testing.T) {
		for name, server := range map[string]struct {
			id    uint64
			query string
			frame []byte
		}{
			"legacy native server":          {1, address, legacyRegistrationFrame(1, lan, rig.port)},
			"Echo-RS with its levels":       {2, address + echoRSQuery, echoRSRegistrationFrame(2, lan, rig.port, evr.ToSymbol("mpl_arena_a"))},
			"a server that names its login": {3, address, nevrRuntimeRegistrationFrame(session, 3, lan, rig.port)},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel() // each registration waits two seconds for the server to start
				a := atHostsAddress.register(t, server.query, server.frame)
				require.Nil(t, a.err)
				require.False(t, a.closed, "the backend closed the socket of a server it should keep")
				require.Equal(t, server.id, a.success.ServerId)
				g := rig.presence(t, server.id)
				require.NotNil(t, g, "the server is not in its host's guild")
				require.Equal(t, rig.host, g.OperatorID)
			})
		}
	})
}

// A session token gives a socket its user and no login. Until it logs in, a request that needs the player's profile is answered
// on such a socket as on a device's, which has no user, whether logins are given back after a restart or not: the socket is
// closed for the player's own profile, and gets an Unrequire and stays open for the others. After a login they are served.
func TestTokenSocketWithoutALoginIsAnsweredLikeADevices(t *testing.T) {
	for _, restores := range []bool{false, true} {
		withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: restores})
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		requests := func(loginID uuid.UUID) []evr.Message {
			return []evr.Message{
				profileRequest(loginID, xpid),
				&evr.UpdateClientProfile{LoginSessionID: loginID, XPID: xpid},
				&evr.OtherUserProfileRequest{EvrId: xpid},
				&evr.DocumentRequest{Language: "en", Type: "eula"},
			}
		}
		for i, request := range requests(uuid.Must(uuid.NewV1())) {
			t.Run(fmt.Sprintf("%T, restores %t", request, restores), func(t *testing.T) {
				device, token := rig.openSocket(t), rig.openSocketAs(t, "a token", "")
				answer := device.firstAnswer(t, request)
				require.Equal(t, answer, token.firstAnswer(t, request))
				if i == 0 {
					require.Equal(t, socketClosed, answer)
					return
				}
				require.Equal(t, fmt.Sprintf("%#016x", uint64(evr.SymbolOf(unrequireMessage))), answer)
				token.logIn(t, xpid, loginProfileJSON(questBuild)) // it is open
			})
		}
		t.Run(fmt.Sprintf("logged in, restores %t", restores), func(t *testing.T) {
			socket := rig.openSocketAs(t, "a token", "")
			loginID, _ := socket.logIn(t, xpid, loginProfileJSON(questBuild))
			for _, request := range requests(loginID) {
				socket.send(t, request)
				require.NotZero(t, socket.answer(t), "%T closed the socket", request)
			}
		})
	}
}
