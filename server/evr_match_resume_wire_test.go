package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/intinig/go-openskill/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// matchServer is a game server that goes on with its match, as Echo-RS does: its side of the socket.
type matchServer struct {
	conn *websocket.Conn
	mu   sync.Mutex
	got  []evr.Message
}

func (r *registrationRig) openMatchServer(t *testing.T, query string) *matchServer {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(r.url+echoRSQuery+",resume_match"+query, http.Header{"Authorization": {"Bearer " + r.token}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	s := &matchServer{conn: conn}
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			messages, _ := evr.ParsePacket(data)
			s.mu.Lock()
			s.got = append(s.got, messages...)
			s.mu.Unlock()
		}
	}()
	return s
}

func (s *matchServer) send(t *testing.T, message evr.Message) {
	t.Helper()
	data, err := evr.Marshal(message)
	require.NoError(t, err)
	require.NoError(t, s.conn.WriteMessage(websocket.BinaryMessage, data))
}

func (s *matchServer) say(t *testing.T, envelope *rtapi.Envelope) {
	t.Helper()
	message, err := evr.NewNEVRProtobufMessageV1(envelope)
	require.NoError(t, err)
	s.send(t, message)
}

// register sends the registration and waits for its answer.
func (s *matchServer) register(t *testing.T, port uint16) {
	t.Helper()
	require.NoError(t, s.conn.WriteMessage(websocket.BinaryMessage, legacyRegistrationFrame(77, net.IPv4(192, 168, 1, 5), port)))
	s.until(t, "the registration's success", func(m evr.Message) bool { _, ok := m.(*evr.BroadcasterRegistrationSuccess); return ok })
}

func (s *matchServer) saw(is func(evr.Message) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.got {
		if is(m) {
			return true
		}
	}
	return false
}

func (s *matchServer) until(t *testing.T, what string, is func(evr.Message) bool) {
	t.Helper()
	require.Eventually(t, func() bool { return s.saw(is) }, 10*time.Second, 10*time.Millisecond, what)
}

// offer says which match the server still has, and returns the answer.
func (s *matchServer) offer(t *testing.T, lobby uuid.UUID, entrants ...uuid.UUID) *evr.GameServerResumeMatchResult {
	t.Helper()
	var result *evr.GameServerResumeMatchResult
	s.send(t, &evr.GameServerResumeMatch{LobbyID: lobby, EntrantIDs: entrants})
	s.until(t, "an answer to the offer", func(m evr.Message) bool {
		r, ok := m.(*evr.GameServerResumeMatchResult)
		if !ok || r.Ready {
			return false
		}
		result = r
		return true
	})
	return result
}

// mayResume is what a server that connects with resume=1 hears first.
func mayResume(m evr.Message) bool {
	r, ok := m.(*evr.GameServerResumeMatchResult)
	return ok && r.Ready
}

func accepted(entrant uuid.UUID) func(evr.Message) bool {
	return func(m evr.Message) bool {
		p, ok := m.(*evr.NEVRProtobufMessageV1)
		if !ok {
			return false
		}
		env := &rtapi.Envelope{}
		if proto.Unmarshal(p.Payload, env) != nil {
			return false
		}
		for _, id := range env.GetLobbyEntrantsAccept().GetEntrantIds() {
			if id == entrant.String() {
				return true
			}
		}
		return false
	}
}

func (r *registrationRig) storedMatches(t *testing.T, lobby uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, r.nk.db.QueryRow("SELECT count(*) FROM storage WHERE collection = $1 AND key = $2", RunningMatchCollection, lobby.String()).Scan(&n))
	return n
}

// noSchedule resets no leaderboards.
type noSchedule struct{ LeaderboardScheduler }

func (noSchedule) Update() {}

// runScoredMatches runs matches with what a player's leaving one writes to.
func (r *registrationRig) runScoredMatches(t *testing.T) *LocalMatchRegistry {
	t.Helper()
	r.nk.leaderboardScheduler = noSchedule{}
	r.nk.leaderboardRankCache = NewLocalLeaderboardRankCache(context.Background(), zap.NewNop(), r.nk.db, r.nk.config.GetLeaderboard(), r.nk.leaderboardCache)
	return r.runMatches(t)
}

// entrantOf is the entrant ID that the match gave a session's player.
func (r *registrationRig) entrantOf(session *sessionWS) uuid.UUID {
	tracker := r.tracker.(*LocalTracker)
	tracker.RLock()
	defer tracker.RUnlock()
	for p := range tracker.presencesBySession[session.id] {
		if p.Stream.Mode == StreamModeEntrant {
			return p.Stream.Subject
		}
	}
	return uuid.Nil
}

// This process ends under a running match and starts anew. The game server brings the match back under its ID; the player
// whose game reopens its sockets is in it again without having asked for anything; the one whose game is gone holds their
// seat until the server says they left.
func TestMatchOutlivesARestart(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	ctx := context.Background()
	rig := newRegistrationRig(t, zap.NewNop())
	registry := rig.runScoredMatches(t)

	server := rig.openMatchServer(t, "")
	server.register(t, rig.port)
	require.False(t, server.saw(mayResume), "not asked")
	var matchID MatchID
	require.Eventually(t, func() bool {
		registry.FlushPendingLabelUpdates()
		matches, err := rig.nk.MatchList(ctx, 10, true, "", nil, nil, "")
		if err != nil || len(matches) != 1 {
			return false
		}
		matchID = MatchIDFromStringOrNil(matches[0].MatchId)
		return true
	}, 10*time.Second, 20*time.Millisecond, "the match the server waits in")
	label, err := LobbyPrepareSession(ctx, rig.nk, matchID, &MatchSettings{Mode: evr.ModeArenaPublic, Level: evr.LevelArena, GroupID: rig.guild, SpawnedBy: rig.host.String(), StartTime: time.Now()})
	require.NoError(t, err)

	// Two players join.
	type player struct {
		xpid    evr.EvrId
		loginID uuid.UUID
		entrant *EvrMatchPresence
	}
	players := make([]player, 2)
	for i := range players {
		p := &players[i]
		p.xpid = rig.headsetOf(t, rig.anotherPlayer(t))
		p.loginID, _ = rig.openSocket(t).logIn(t, p.xpid, loginProfileJSON(questBuild))
		session := rig.loginSession(p.loginID)
		require.NotNil(t, session)
		p.entrant, err = EntrantPresenceFromSession(session, uuid.Nil, evr.TeamBlue+i, types.Rating{}, rig.guild.String(), 0, "")
		require.NoError(t, err)
		serverSession := rig.nk.sessionRegistry.Get(label.GameServer.SessionID)
		require.NoError(t, LobbyJoinEntrants(zap.NewNop(), registry, rig.tracker, session, serverSession, label, p.entrant))
		p.entrant.EntrantID = rig.entrantOf(session)
		require.False(t, p.entrant.EntrantID.IsNil())
		server.say(t, &rtapi.Envelope{Message: &rtapi.Envelope_LobbyEntrantConnected{LobbyEntrantConnected: &rtapi.LobbyEntrantsConnectedMessage{
			LobbySessionId: matchID.UUID.String(), EntrantIds: []string{p.entrant.EntrantID.String()}}}})
		server.until(t, fmt.Sprintf("player %d accepted", i), accepted(p.entrant.EntrantID))
	}
	require.Eventually(t, func() bool {
		stored, err := loadRunningMatch(ctx, rig.nk, matchID)
		return err == nil && len(stored.Entrants) == 2
	}, 10*time.Second, 20*time.Millisecond, "the match is stored with both")
	before, err := MatchLabelByID(ctx, rig.nk, matchID)
	require.NoError(t, err)
	entrants := []uuid.UUID{players[0].entrant.EntrantID, players[1].entrant.EntrantID}

	// The process is gone, and there again with nothing in memory.
	registry.Stop(0)
	rig = rig.restart(t)
	registry = rig.runScoredMatches(t)

	server = rig.openMatchServer(t, "&resume=1")
	server.until(t, "that it may bring its match back", mayResume)
	result := server.offer(t, uuid.Must(uuid.NewV4()))
	require.False(t, result.OK || result.Retry, "a match that never was: %v", result)
	server = rig.openMatchServer(t, "&resume=1")
	result = server.offer(t, matchID.UUID, append(entrants, uuid.Must(uuid.NewV4()))...)
	require.True(t, result.OK, "%v", result)
	server.register(t, rig.port)

	after, err := MatchLabelByID(ctx, rig.nk, matchID)
	require.NoError(t, err, "under the ID it had")
	require.Equal(t, before.Mode, after.Mode)
	require.Equal(t, before.Level, after.Level)
	require.True(t, before.StartTime.Equal(after.StartTime))
	require.Equal(t, 2, after.Size, "both are still playing")
	registry.FlushPendingLabelUpdates()
	matches, err := rig.nk.MatchList(ctx, 10, true, "", nil, nil, "")
	require.NoError(t, err)
	require.Len(t, matches, 1, "no parking match beside it")

	// While it is open here, nobody else can bring it.
	twin := rig.openMatchServer(t, "&resume=1")
	result = twin.offer(t, matchID.UUID, entrants...)
	require.True(t, !result.OK && result.Retry, "%v", result)

	// The first player's game reopens its login socket and goes on.
	socket := rig.openSocket(t)
	socket.send(t, profileRequest(players[0].loginID, players[0].xpid))
	require.Equal(t, answerProfile, socket.answer(t))
	server.until(t, "the player is back", accepted(entrants[0]))
	back, err := PresenceByEntrantID(rig.nk, matchID, entrants[0])
	require.NoError(t, err)
	require.Equal(t, rig.loginSession(players[0].loginID).ID(), back.SessionID)
	size := func() int {
		l, err := MatchLabelByID(ctx, rig.nk, matchID)
		if err != nil {
			return -1
		}
		return l.Size
	}
	time.Sleep(time.Second) // the match runs on
	require.Equal(t, 2, size())

	// The second one's game is gone. Then the first leaves as anybody does.
	leave := func(entrant uuid.UUID) {
		server.say(t, &rtapi.Envelope{Message: &rtapi.Envelope_LobbyEntrantRemoved{LobbyEntrantRemoved: &rtapi.LobbyEntrantRemovedMessage{
			LobbySessionId: matchID.UUID.String(), EntrantId: entrant.String()}}})
	}
	leave(entrants[1])
	require.Eventually(t, func() bool { return size() == 1 }, 5*time.Second, 20*time.Millisecond, "the seat is free")
	leave(entrants[0])
	require.Eventually(t, func() bool { return size() <= 0 }, 5*time.Second, 20*time.Millisecond, "everybody left")

	// The server ends the match: nothing is left to resume.
	server.say(t, &rtapi.Envelope{Message: &rtapi.Envelope_LobbySessionEvent{LobbySessionEvent: &rtapi.LobbySessionEventMessage{
		LobbySessionId: matchID.UUID.String(), Code: int32(rtapi.LobbySessionEventMessage_CODE_ENDED)}}})
	require.Eventually(t, func() bool { return rig.storedMatches(t, matchID.UUID) == 0 }, 5*time.Second, 20*time.Millisecond)
}

// Only the operator on whose server a match was gets it back.
func TestAnotherOperatorsMatchIsNotResumed(t *testing.T) {
	rig := newRegistrationRig(t, zap.NewNop())
	rig.runMatches(t)
	lobby := uuid.Must(uuid.NewV4())
	runningMatches.put(rig.evr.runtimeLogger, rig.nk, lobby, fmt.Sprintf(`{"label":{"broadcaster":{"oper":"%s"}},"entrants":[]}`, uuid.Must(uuid.NewV4())))
	require.Eventually(t, func() bool { return rig.storedMatches(t, lobby) == 1 }, 5*time.Second, 20*time.Millisecond)
	result := rig.openMatchServer(t, "&resume=1").offer(t, lobby)
	require.False(t, result.OK || result.Retry)
	require.Equal(t, "another operator's match", result.Reason)
}
