package server

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

// These tests refuse a login over a real socket and look at what it leaves: on the backend's side of the socket, in the
// answers to the requests that follow, and in what is stored.

const byNothing = "nothing" // a socket that brings only the server key, as a game without a password or a token

// socketWith opens a socket that has its user by one of the ways of signedIn, or by nothing none, and returns the backend's
// side of it too.
func (r *registrationRig) socketWith(t *testing.T, p *loginPlayer, by string) (*gameSocket, *sessionWS) {
	t.Helper()
	known := map[uuid.UUID]bool{}
	r.nk.sessionRegistry.Range(func(s Session) bool { known[s.ID()] = true; return true })
	var conn *websocket.Conn
	if by == byNothing {
		conn = r.dialGame(t, p, r.key, nil)
	} else {
		conn = r.signedIn(t, p, by)
	}
	var session *sessionWS
	require.Eventually(t, func() bool {
		r.nk.sessionRegistry.Range(func(s Session) bool {
			if !known[s.ID()] {
				session = s.(*sessionWS)
			}
			return session == nil
		})
		return session != nil
	}, 5*time.Second, time.Millisecond)
	return &gameSocket{conn: conn}, session
}

// onSocket is whom a socket is for: its user, and every field of its parameters. What a field points to is told by its
// address, and what is behind an atomic by its value.
func onSocket(session *sessionWS) map[string]any {
	session.Lock()
	defer session.Unlock()
	params, _ := LoadParams(session.ctx)
	all := map[string]any{"user": session.userID, "username": session.Username(), "context": fmt.Sprintf("%p", session.ctx), "logger": fmt.Sprintf("%p", session.logger)}
	fields := reflect.ValueOf(params).Elem()
	for i := range fields.NumField() {
		name, field := fields.Type().Field(i).Name, fields.Field(i)
		if field.Type() == reflect.TypeFor[sync.Once]() {
			continue
		}
		field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
		if field.Kind() == reflect.Pointer && !field.IsNil() {
			if load := field.MethodByName("Load"); load.IsValid() {
				field = load.Call(nil)[0]
			}
		}
		switch field.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
			all[name] = fmt.Sprintf("%p", field.Interface())
		default:
			all[name] = field.Interface()
		}
	}
	return all
}

const socketClosed = "the socket was closed"

// firstAnswer sends a request and returns the symbol of the first message that comes back for it, or socketClosed.
func (s *gameSocket) firstAnswer(t *testing.T, request evr.Message) string {
	t.Helper()
	s.send(t, request)
	require.NoError(t, s.conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	_, data, err := s.conn.ReadMessage()
	if err != nil {
		require.False(t, timedOut(err), "no answer and no close in 20 seconds")
		return socketClosed
	}
	return fmt.Sprintf("%#016x", binary.LittleEndian.Uint64(data[8:16]))
}

// stored is what the backend keeps of a player: when and how their account was written last, and the version of each object.
func (r *registrationRig) stored(t *testing.T, player uuid.UUID) string {
	t.Helper()
	var account, objects string
	require.NoError(t, r.nk.db.QueryRow("SELECT update_time::text || ' ' || metadata::text FROM users WHERE id = $1", player).Scan(&account))
	require.NoError(t, r.nk.db.QueryRow("SELECT COALESCE(string_agg(collection || '/' || key || ' ' || version, ', ' ORDER BY collection, key), '') FROM storage WHERE user_id = $1", player).Scan(&objects))
	return account + "; " + objects
}

func (r *registrationRig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := r.nk.db.Exec(query, args...)
	require.NoError(t, err)
}

// deniedAddress is a storage index that finds one thing: while by is set, that this account denied every address.
type deniedAddress struct {
	unindexedStorage
	by atomic.String
}

func (d *deniedAddress) List(_ context.Context, _ uuid.UUID, index, query string, _ int, _ []string, _ string) (*api.StorageObjects, string, error) {
	found := &api.StorageObjects{}
	if by := d.by.Load(); by != "" && index == LoginHistoryCacheIndex && strings.Contains(query, "denied_client_addrs") {
		found.Objects = append(found.Objects, &api.StorageObject{UserId: by})
	}
	return found, "", nil
}

// changeRig is what brings a refusal about for a player, or ends it.
type changeRig func(t *testing.T, r *registrationRig, p *loginPlayer)

func disableAccount(t *testing.T, r *registrationRig, p *loginPlayer) {
	r.exec(t, "UPDATE users SET disable_time = now() WHERE id = $1", p.id)
}

func enableAccount(t *testing.T, r *registrationRig, p *loginPlayer) {
	r.exec(t, "UPDATE users SET disable_time = '1970-01-01 00:00:00 UTC' WHERE id = $1", p.id)
}

func denyAddress(_ *testing.T, r *registrationRig, _ *loginPlayer) {
	r.nk.storageIndex.(*deniedAddress).by.Store(r.host.String())
}

func allowAddress(_ *testing.T, r *registrationRig, _ *loginPlayer) {
	r.nk.storageIndex.(*deniedAddress).by.Store("")
}

// addABot gives the backend a Discord bot. With one, a player is asked to approve an address they have not logged in from.
func addABot(t *testing.T, r *registrationRig, _ *loginPlayer) {
	dg, err := discordgo.New("Bot none")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: &nicknames{}}
	dg.State.User = &discordgo.User{ID: "100000000000000004", Username: "bot"}
	r.evr.appBot = &DiscordAppBot{dg: dg, db: r.nk.db}
}

func approveAddress(t *testing.T, r *registrationRig, p *loginPlayer) {
	history := NewLoginHistory(p.id.String())
	require.NoError(t, StorableRead(context.Background(), r.nk, p.id.String(), history, true))
	history.AuthorizeIP("127.0.0.1")
	require.NoError(t, StorableWrite(context.Background(), r.nk, p.id.String(), history))
}

func nothingToDo(*testing.T, *registrationRig, *loginPlayer) {}

func forgetSettings(*testing.T, *registrationRig, *loginPlayer) {
	ServiceSettingsUpdate(&ServiceSettingsData{})
}

// refusedLogins are logins with a player's own headset that are refused, from the first check of a login to one of the last.
var refusedLogins = []struct {
	why       string
	password  string // the account's, "" for none
	game      string // what the game says of itself, "" for the stock game on PC
	settings  ServiceSettingsData
	set, lift changeRig
}{
	{why: "the client must update", game: loginProfileJSON(pcBuild, nevrDeclaration), settings: ServiceSettingsData{RequireNEVRClientUpdate: true},
		set: nothingToDo, lift: forgetSettings},
	{why: "too many failed tries", set: func(_ *testing.T, r *registrationRig, p *loginPlayer) {
		for range maxAttemptsAccount {
			r.evr.loginAttemptCache.Add(p.discord, "127.0.0.1")
		}
	}, lift: nothingToDo},
	{why: "the account has a password", password: "player-password", set: nothingToDo, lift: func(t *testing.T, r *registrationRig, p *loginPlayer) {
		r.exec(t, "UPDATE users SET email = NULL, password = NULL WHERE id = $1", p.id)
	}},
	{why: "the version of the game is blocked", game: loginProfileJSON(questBuild, evrQuestDeclaration), settings: ServiceSettingsData{BlockedQuestVersions: []string{"0.11.10"}},
		set: nothingToDo, lift: forgetSettings},
	{why: "the account is disabled", set: disableAccount, lift: enableAccount},
	{why: "the address is denied", set: denyAddress, lift: allowAddress},
	{why: "the address is not approved", set: addABot, lift: approveAddress},
	{why: "the player is in no guild", set: func(t *testing.T, r *registrationRig, p *loginPlayer) {
		r.exec(t, "DELETE FROM group_edge WHERE source_id = $1 OR destination_id = $1", p.id)
		r.exec(t, "UPDATE users SET metadata = metadata - 'active_group_id' WHERE id = $1", p.id)
	}, lift: func(t *testing.T, r *registrationRig, p *loginPlayer) {
		for _, edge := range [][2]uuid.UUID{{p.id, r.guild}, {r.guild, p.id}} {
			r.exec(t, "INSERT INTO group_edge (source_id, position, update_time, destination_id, state) VALUES ($1, $2, now(), $3, 2)", edge[0], time.Now().UnixNano(), edge[1])
		}
	}},
}

// A socket without a user has none after a refused login either. Whatever its game asks for next is answered as on a socket
// that never tried to log in, and changes nothing of the player whose headset it was. The next login on it is as good as a
// first one.
func TestRefusedLoginLeavesASocketWithoutAUser(t *testing.T) {
	for _, tc := range refusedLogins {
		t.Run(tc.why, func(t *testing.T) {
			settings := tc.settings
			withServiceSettings(t, &settings)
			rig := newRegistrationRig(t, zap.NewNop())
			rig.nk.storageIndex = &deniedAddress{}
			player := rig.player(t, tc.password)
			rig.exec(t, "UPDATE users SET metadata = metadata || jsonb_build_object('active_group_id', $2::text) WHERE id = $1", player.id, rig.guild.String()) // as after a first login
			tc.set(t, rig, player)
			game := cmp.Or(tc.game, loginProfileJSON(pcBuild))

			login := uuid.Must(uuid.NewV1())
			for _, request := range []evr.Message{
				profileRequest(login, player.headset),
				&evr.UpdateClientProfile{LoginSessionID: login, XPID: player.headset, Payload: evr.ClientProfile{TeamName: "somebody else"}},
				&evr.OtherUserProfileRequest{EvrId: player.headset},
				&evr.DocumentRequest{Language: "en", Type: "eula"},
				findRequest(login, player.headset),
			} {
				untouched, _ := rig.socketWith(t, player, byNothing)
				socket, session := rig.socketWith(t, player, byNothing)
				before := onSocket(session)
				refusal(t, logInWith(t, socket.conn, player.headset, game))
				assert.Equal(t, before, onSocket(session), "the refused login left something on its socket")
				stored := rig.stored(t, player.id)
				assert.Equal(t, untouched.firstAnswer(t, request), socket.firstAnswer(t, request), "the answer to %T", request)
				assert.Equal(t, stored, rig.stored(t, player.id), "%T changed what is stored", request)
			}

			socket, _ := rig.socketWith(t, player, byNothing)
			refusal(t, logInWith(t, socket.conn, player.headset, game))
			tc.lift(t, rig, player)
			rig.evr.loginAttemptCache.Reset(player.discord)
			require.Equal(t, player.id, rig.loggedIn(t, logInWith(t, socket.conn, player.headset, game)), "the next login on the same socket")
			socket.send(t, profileRequest(login, player.headset))
			require.Equal(t, answerProfile, socket.answer(t))
		})
	}
}

// A socket that has its user, by its address, a token or an earlier login, still has that one after a refused login, with all
// that belongs to them, and not the player whose headset was refused.
func TestRefusedLoginLeavesTheSocketsOwnUser(t *testing.T) {
	for _, tc := range []struct {
		why       string
		another   bool // it is the headset of another account
		set, lift changeRig
	}{
		{"the headset of another account", true, nothingToDo, nothingToDo},
		{"their account was disabled meanwhile", false, disableAccount, enableAccount},
		{"their address was denied meanwhile", false, denyAddress, allowAddress},
	} {
		for _, by := range []string{byPassword, byToken, byEarlierLogin} {
			t.Run(tc.why+", signed in by "+by, func(t *testing.T) {
				withServiceSettings(t, &ServiceSettingsData{})
				rig := newRegistrationRig(t, zap.NewNop())
				rig.nk.storageIndex = &deniedAddress{}
				password := "player-password"
				if by == byEarlierLogin {
					password = ""
				}
				player, other := rig.player(t, password), rig.player(t, "")
				socket, session := rig.socketWith(t, player, by)
				require.Equal(t, player.id, session.UserID())
				before := onSocket(session)

				tc.set(t, rig, player)
				headset := player.headset
				if tc.another {
					headset = other.headset
				}
				refusal(t, logIn(t, socket.conn, headset))
				require.Equal(t, before, onSocket(session))

				tc.lift(t, rig, player)
				require.Equal(t, player.id, rig.loggedIn(t, logIn(t, socket.conn, player.headset)))
			})
		}
	}
}
