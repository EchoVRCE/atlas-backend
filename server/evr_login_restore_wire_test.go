package server

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// These tests play the game's side of a backend restart over real websockets: the login, the new process on the same
// database, the sockets that come back without a login and the requests that name the old one. Nothing in this file but
// the switch is newer than the restore of a login, so the same file on the code from before it shows what a restart cost.

// restart is the backend after a restart: a new process with nothing in memory, on the same database.
func (r *registrationRig) restart(t *testing.T) *registrationRig {
	t.Helper()
	return startRegistrationRig(t, zap.NewNop(), r.nk.db, r.guilds, r.host, r.guild)
}

// linkedHeadset is a headset that is linked to the rig's player.
func (r *registrationRig) linkedHeadset(t *testing.T) evr.EvrId {
	t.Helper()
	return r.headsetOf(t, r.host)
}

func (r *registrationRig) headsetOf(t *testing.T, player uuid.UUID) evr.EvrId {
	t.Helper()
	xpid := loginTestXPID()
	_, err := r.nk.db.Exec("INSERT INTO user_device (id, user_id) VALUES ($1, $2)", xpid.String(), player)
	require.NoError(t, err)
	return xpid
}

// gameSocket is one of a game's websockets.
type gameSocket struct {
	conn    *websocket.Conn
	pending []byte // read and not looked at yet
}

// openSocket opens a socket as the game does, with the server key, and leaves it silent.
func (r *registrationRig) openSocket(t *testing.T, headers ...string) *gameSocket {
	t.Helper()
	header := http.Header{"Authorization": {"Bearer " + r.key}}
	for i := 0; i+1 < len(headers); i += 2 {
		header.Set(headers[i], headers[i+1])
	}
	// The name keeps the login from asking Discord, which this backend does not have, for the player's nickname.
	conn, _, err := websocket.DefaultDialer.Dial(r.url+"&ign=player", header)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &gameSocket{conn: conn}
}

func (s *gameSocket) send(t *testing.T, message evr.Message) {
	t.Helper()
	data, err := evr.Marshal(message)
	require.NoError(t, err)
	if _, ok := message.(*evr.LobbyFindSessionRequest); ok {
		// The game writes three bytes of padding after the flags, which the decoder skips and the encoder leaves out.
		payload := append(append(append([]byte{}, data[24:77]...), 0, 0, 0), data[77:]...)
		data = evrFrame(binary.LittleEndian.Uint64(data[8:16]), payload)
	}
	require.NoError(t, s.conn.WriteMessage(websocket.BinaryMessage, data))
}

// timedOut is whether a read ended for want of a message, not because the socket was closed.
func timedOut(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// answer is the next message on the socket, an Unrequire left out: its symbol, or 0 when the backend closed the socket.
func (s *gameSocket) answer(t *testing.T) evr.Symbol {
	t.Helper()
	for {
		for len(s.pending) >= 24 {
			symbol, n := evr.Symbol(binary.LittleEndian.Uint64(s.pending[8:16])), binary.LittleEndian.Uint64(s.pending[16:24])
			require.LessOrEqual(t, n, uint64(len(s.pending)-24))
			s.pending = s.pending[24+n:]
			if symbol != evr.SymbolOf(&evr.STcpConnectionUnrequireEvent{}) {
				return symbol
			}
		}
		require.NoError(t, s.conn.SetReadDeadline(time.Now().Add(20*time.Second)))
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			require.False(t, timedOut(err), "no answer and no close in 20 seconds")
			return 0
		}
		s.pending = data
	}
}

// logIn logs a game in on its login socket, which stays open, and returns the id of the login and the answer as sent.
func (s *gameSocket) logIn(t *testing.T, xpid evr.EvrId, profile string) (loginID uuid.UUID, answer []byte) {
	t.Helper()
	require.True(t, json.Valid([]byte(profile)), profile)
	p := make([]byte, 16) // no previous session
	p = binary.LittleEndian.AppendUint64(p, uint64(xpid.PlatformCode))
	p = binary.LittleEndian.AppendUint64(p, xpid.AccountId)
	p = append(append(p, profile...), 0)
	require.NoError(t, s.conn.WriteMessage(websocket.BinaryMessage, evrFrame(0xbdb41ea9e67b200a, p)))

	require.NoError(t, s.conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	_, answer, err := s.conn.ReadMessage()
	require.NoError(t, err)
	messages, err := evr.ParsePacket(answer)
	require.NoError(t, err)
	require.IsType(t, &evr.LoginSuccess{}, messages[0], "%v", messages[0])
	return messages[0].(*evr.LoginSuccess).GetLoginSessionID(), answer
}

// The requests of a game that goes on with a login.
func profileRequest(loginID uuid.UUID, xpid evr.EvrId) evr.Message {
	return &evr.LoggedInUserProfileRequest{Session: loginID, EvrID: xpid}
}

// findRequest asks for something that the lobby service refuses at once, with a message: to spectate a social lobby.
func findRequest(loginID uuid.UUID, xpid evr.EvrId) evr.Message {
	return &evr.LobbyFindSessionRequest{
		VersionLock: evr.Symbol(uint64(wireVersionLock)), Mode: evr.ModeSocialPublic, Level: evr.LevelUnspecified, Platform: evr.ToSymbol("OVR"),
		LoginSessionID: loginID, SessionSettings: evr.LobbySessionSettings{AppID: "1369078409873402", Mode: int64(evr.ModeSocialPublic)},
		Entrants: []evr.Entrant{{EvrID: xpid, Role: int8(evr.TeamSpectator)}},
	}
}

func remoteLog(xpid evr.EvrId) evr.Message {
	return &evr.RemoteLogSet{EvrID: xpid, LogLevel: evr.Info, Logs: []string{`{"message":"Load Stats","message_type":"LOAD_STATS"}`}}
}

var (
	answerProfile      = evr.SymbolOf(&evr.LoggedInUserProfileSuccess{})
	answerOtherProfile = evr.SymbolOf(&evr.OtherUserProfileSuccess{})
	answerFindRefused  = evr.SymbolOf(&evr.LobbySessionFailurev4{})
)

var restartedClients = []struct{ name, profile string }{
	{"stock game on PC", loginProfileJSON(pcBuild)},
	{"stock game on Quest", loginProfileJSON(questBuild)},
	{"EVR-Runtime on PC", loginProfileJSON(pcBuild, evrPCDeclaration)},
	{"EVR-Runtime on Quest", loginProfileJSON(questBuild, evrQuestDeclaration)},
}

// A game whose login socket names the old login first goes on as if nothing had been restarted, on that socket and on its
// matching socket; and again after a second restart.
func TestGameGoesOnAfterARestart(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	for _, c := range restartedClients {
		t.Run(c.name, func(t *testing.T) {
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			loginID, _ := rig.openSocket(t).logIn(t, xpid, c.profile)

			for _, restart := range []string{"first", "second"} {
				rig = rig.restart(t)
				login := rig.openSocket(t)
				login.send(t, profileRequest(loginID, xpid))
				require.Equal(t, answerProfile, login.answer(t), "%s restart: the login socket (0: closed)", restart)

				matching := rig.openSocket(t)
				matching.send(t, findRequest(loginID, xpid))
				require.Equal(t, answerFindRefused, matching.answer(t), "%s restart: the matching socket (0: closed)", restart)

				login.send(t, &evr.OtherUserProfileRequest{EvrId: xpid})
				require.Equal(t, answerOtherProfile, login.answer(t), "%s restart: another request on the login socket (0: closed)", restart)
			}
		})
	}
}

// A login socket that comes back silent names nobody, and the first the backend hears of the old login is a request on the
// matching socket. That one is served; so is the login socket, from the first remote log on, which is what a silent login
// socket sends by itself.
func TestGameGoesOnWhenItsMatchingSocketSpeaksFirst(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	for _, c := range restartedClients {
		t.Run(c.name, func(t *testing.T) {
			rig := newRegistrationRig(t, zap.NewNop())
			xpid := rig.linkedHeadset(t)
			loginID, _ := rig.openSocket(t).logIn(t, xpid, c.profile)

			rig = rig.restart(t)
			login, matching := rig.openSocket(t), rig.openSocket(t)
			matching.send(t, findRequest(loginID, xpid))
			require.Equal(t, answerFindRefused, matching.answer(t), "the matching socket (0: closed)")

			login.send(t, remoteLog(xpid))
			login.send(t, &evr.OtherUserProfileRequest{EvrId: xpid})
			require.Equal(t, answerOtherProfile, login.answer(t), "the login socket (0: closed)")
			login.send(t, profileRequest(loginID, xpid))
			require.Equal(t, answerProfile, login.answer(t), "the login socket, naming the login (0: closed)")

			matching.send(t, findRequest(loginID, xpid))
			require.Equal(t, answerFindRefused, matching.answer(t), "the matching socket again (0: closed)")
		})
	}
}

// A login that is given out is answered with the same bytes as before logins were stored, whether this one is or not: the
// success, its Unrequire and the settings, in one frame and nothing after it.
func TestLoginAnswerBytes(t *testing.T) {
	for _, stored := range []bool{false, true} {
		withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: stored})
		rig := newRegistrationRig(t, zap.NewNop())
		for _, c := range restartedClients {
			t.Run(fmt.Sprintf("%s, stored %t", c.name, stored), func(t *testing.T) {
				xpid := rig.linkedHeadset(t)
				socket := rig.openSocket(t)
				loginID, answer := socket.logIn(t, xpid, c.profile)
				want, err := evr.Marshal(evr.NewLoginSuccess(loginID, xpid), unrequireMessage, evr.NewDefaultGameSettings())
				require.NoError(t, err)
				require.Equal(t, want, answer)

				require.NotNil(t, rig.nk.sessionRegistry.Get(loginID), "the login's id is its socket's")
				require.NoError(t, socket.conn.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
				_, more, err := socket.conn.ReadMessage()
				require.True(t, timedOut(err), "%d more bytes after the login's answer: %v", len(more), err)
			})
		}
	}
}
