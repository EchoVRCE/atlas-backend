package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	nkrtapi "github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// keptSeatMatch is a full public match, 4 against 4, driven as the match handler drives it.
type keptSeatMatch struct {
	*testing.T
	m      *EvrMatch
	state  *MatchLabel
	nk     *reconnectLeaderboardSpyModule
	logger *captureLogger
	lost   *EvrMatchPresence // a blue player
	tick   int64
}

func newKeptSeatMatch(t *testing.T, mode evr.Symbol, features ...string) *keptSeatMatch {
	t.Helper()
	withServiceSettings(t, &ServiceSettingsData{})
	k := &keptSeatMatch{
		T: t, m: &EvrMatch{}, state: reconnectTestState(mode), logger: newCaptureLogger(),
		nk: &reconnectLeaderboardSpyModule{reconnectTestNakamaModule: &reconnectTestNakamaModule{}},
	}
	k.state.ID.Node = "test-node"
	k.state.StartTime, k.state.levelLoaded = time.Now().Add(-3*time.Minute), true
	k.state.GameServer.Features = features
	for i := range 8 {
		p := keptSeatPlayer(i, evr.TeamBlue+i%2)
		k.state.presenceMap[p.GetSessionId()] = p
		k.state.joinTimestamps[p.GetSessionId()] = time.Now().Add(-2 * time.Minute)
		k.state.participations[p.GetUserId()] = &PlayerParticipation{UserID: p.GetUserId(), Team: TeamIndex(p.RoleAlignment)}
		if i == 0 {
			k.lost = p
		}
	}
	k.state.rebuildCache()
	return k
}

func keptSeatPlayer(i, role int) *EvrMatchPresence {
	p := reconnectTestPlayer(fmt.Sprintf("kept-seat-%d", i), role)
	p.EvrID.AccountId = uint64(5000 + i)
	return p
}

// loseConnection is the backend's connection to the player dropping.
func (k *keptSeatMatch) loseConnection() {
	k.Helper()
	k.leave(runtime.PresenceReasonDisconnect)
}

func (k *keptSeatMatch) leave(reason runtime.PresenceReason) {
	k.Helper()
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_NODE, "test-node") //nolint:staticcheck // the runtime's context key is a plain string
	leave := []runtime.Presence{reconnectTestPresence{EvrMatchPresence: k.lost, reason: reason}}
	k.state = k.m.MatchLeave(ctx, k.logger, nil, k.nk, &reconnectTestDispatcher{}, k.tick, k.state, leave).(*MatchLabel)
	require.NotContains(k, k.state.presenceMap, k.lost.GetSessionId())
}

func (k *keptSeatMatch) loop() {
	k.Helper()
	k.tick++
	k.state = k.m.MatchLoop(context.Background(), k.logger, nil, k.nk, &reconnectTestDispatcher{}, k.tick, k.state, nil).(*MatchLabel)
}

// expire puts the end of the reservation in the past, and lets the match run on.
func (k *keptSeatMatch) expire() {
	k.Helper()
	rr := k.state.reconnectReservations[k.lost.GetUserId()]
	require.NotNil(k, rr)
	rr.Expiry = time.Now().Add(-time.Second)
	k.loop()
}

// serverSaysLeft is the game server's report that an entrant left it.
func (k *keptSeatMatch) serverSaysLeft(entrant uuid.UUID) {
	k.Helper()
	k.serverSays(entrant, rtapi.LobbyEntrantRemovedMessage_CODE_DISCONNECTED)
}

func (k *keptSeatMatch) serverSays(entrant uuid.UUID, code rtapi.LobbyEntrantRemovedMessage_Code) {
	k.Helper()
	pipeline := &EvrPipeline{node: k.state.ID.Node, nk: &RuntimeGoNakamaModule{tracker: &testTracker{}, matchRegistry: &keptSeatRegistry{match: k}}}
	require.NoError(k, pipeline.lobbyEntrantsRemove(zap.NewNop(), &sessionWS{ctx: context.Background()}, &rtapi.Envelope{Message: &rtapi.Envelope_LobbyEntrantRemoved{
		LobbyEntrantRemoved: &rtapi.LobbyEntrantRemovedMessage{LobbySessionId: k.state.ID.UUID.String(), EntrantId: entrant.String(), Code: int32(code)}}}))
}

// keptSeatRegistry has the one match, and a tracker beside it that knows no entrant: their connection is gone.
type keptSeatRegistry struct {
	*mockFollowMatchRegistry
	match *keptSeatMatch
}

func (r *keptSeatRegistry) ListMatches(context.Context, int, *wrapperspb.BoolValue, *wrapperspb.StringValue, *wrapperspb.Int32Value, *wrapperspb.Int32Value, *wrapperspb.StringValue, *wrapperspb.StringValue) ([]*api.Match, []string, error) {
	return []*api.Match{{MatchId: r.match.state.ID.String()}}, nil, nil
}

func (r *keptSeatRegistry) GetState(context.Context, uuid.UUID, string) ([]*nkrtapi.UserPresence, int64, string, error) {
	return nil, 10, r.match.state.GetLabel(), nil
}

func (r *keptSeatRegistry) Signal(ctx context.Context, id, data string) (string, error) {
	k := r.match
	require.Equal(k, k.state.ID.String(), id)
	state, result := k.m.MatchSignal(ctx, k.logger, nil, k.nk, &reconnectTestDispatcher{}, k.tick, k.state, data)
	response := SignalResponse{}
	require.NoError(k, json.Unmarshal([]byte(result), &response))
	require.True(k, response.Success, response.Message)
	k.state = state.(*MatchLabel)
	return result, nil
}

func (k *keptSeatMatch) join(meta *EntrantMetadata) (bool, string) {
	k.Helper()
	state, allowed, reason := k.m.MatchJoinAttempt(context.Background(), k.logger, nil, k.nk, &reconnectTestDispatcher{}, k.tick, k.state, meta.Presence, meta.ToMatchMetadata())
	k.state = state.(*MatchLabel)
	return allowed, reason
}

// comeBack is the lost player joining again, over a new connection.
func (k *keptSeatMatch) comeBack() (bool, string) {
	k.Helper()
	back := *k.lost
	back.SessionID, back.RoleAlignment = uuid.Must(uuid.NewV4()), evr.TeamUnassigned
	return k.join(NewJoinMetadata(&back))
}

func (k *keptSeatMatch) openBlue() int {
	k.Helper()
	n, err := k.state.OpenSlotsByRole(evr.TeamBlue)
	require.NoError(k, err)
	return n
}

// quits is what was written of early quits.
func (k *keptSeatMatch) quits() (boards []string) {
	for _, id := range k.nk.leaderboardWrites {
		if strings.Contains(id, EarlyQuitStatisticID) {
			boards = append(boards, id)
		}
	}
	return boards
}

func (k *keptSeatMatch) logged(msg string) *captureLogEvent {
	for _, level := range []string{"info", "warn"} {
		if e, ok := k.logger.find(level, msg); ok {
			return &e
		}
	}
	return nil
}

// A player whose connection here was lost plays on: nobody gets their seat, by any way in, however long it takes.
func TestKeptSeatIsNotGivenAway(t *testing.T) {
	for _, mode := range []evr.Symbol{evr.ModeArenaPublic, evr.ModeCombatPublic} {
		t.Run(mode.String(), func(t *testing.T) {
			k := newKeptSeatMatch(t, mode, FeatureResumeMatch)
			k.loseConnection()
			require.Zero(t, k.openBlue())
			k.expire()
			k.loop()

			require.Zero(t, k.openBlue(), "what backfill reads")
			require.Zero(t, k.state.OpenPlayerSlots(), "what the lobby finder reads")
			for _, role := range []int{evr.TeamBlue, evr.TeamUnassigned} {
				allowed, reason := k.join(NewJoinMetadata(keptSeatPlayer(20, role)))
				require.False(t, allowed)
				require.Equal(t, ErrJoinRejectReasonLobbyFull.Error(), reason)
			}

			// With an orange seat open too, a party of two does not fit either: one of them would be the fifth.
			for sid, p := range k.state.presenceMap {
				if p.RoleAlignment == evr.TeamOrange {
					delete(k.state.presenceMap, sid)
					break
				}
			}
			k.state.rebuildCache()
			party := &EntrantMetadata{Presence: keptSeatPlayer(21, evr.TeamBlue), Reservations: []*EvrMatchPresence{keptSeatPlayer(22, evr.TeamBlue)}}
			_, _ = k.join(party)
			require.LessOrEqual(t, k.state.CommittedRoleCount(evr.TeamBlue), 4)
		})
	}
}

// A join can come between the end of the window and the match's next tick. The seat is taken then too.
func TestKeptSeatOutlastsTheWindowBeforeTheNextTick(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	k.state.reconnectReservations[k.lost.GetUserId()].Expiry = time.Now().Add(-time.Second)
	allowed, _ := k.join(NewJoinMetadata(keptSeatPlayer(20, evr.TeamBlue)))
	require.False(t, allowed)
	require.Equal(t, 4, k.state.CommittedRoleCount(evr.TeamBlue))
	k.loop()
	require.Zero(t, k.openBlue())
}

// A booked player whose game died on the way was never on the game server, which will not say that they left it. Their join
// runs out with no reason and no entrant, and their seat is held for the window only.
func TestSeatOfAPlayerWhoNeverArrivedIsNotKept(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.leave(runtime.PresenceReasonUnknown)
	require.Zero(t, k.openBlue())
	k.expire()
	require.Equal(t, 1, k.openBlue())
	require.Empty(t, k.state.reconnectReservations)
	require.NotNil(t, k.logged("Reconnect reservation expired."))
	allowed, reason := k.join(NewJoinMetadata(keptSeatPlayer(20, evr.TeamBlue)))
	require.True(t, allowed, reason)
}

// Backfill evens the teams by who is playing, a lost player on the game server included.
func TestBackfillCountsAKeptSeat(t *testing.T) {
	for features, want := range map[string]int{FeatureResumeMatch: 4, "server_mute": 3} {
		k := newKeptSeatMatch(t, evr.ModeArenaPublic, features)
		k.loseConnection()
		for sid, p := range k.state.presenceMap {
			if p.RoleAlignment == evr.TeamOrange {
				delete(k.state.presenceMap, sid)
				break
			}
		}
		k.state.rebuildCache()
		nk := &RuntimeGoNakamaModule{matchRegistry: &keptSeatRegistry{match: k}}
		matches, err := NewPostMatchmakerBackfill(zap.NewNop(), nk, nil, nil, nil, nil).GetBackfillMatches(context.Background(), uuid.Nil, evr.ModeArenaPublic)
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.Equal(t, map[int]int{evr.TeamBlue: want, evr.TeamOrange: 3}, matches[0].TeamCounts, features)
		require.Equal(t, map[int]int{evr.TeamBlue: 0, evr.TeamOrange: 1}, matches[0].OpenSlots, features)
	}
}

// The label counts the lost player as it does during the crash recovery window: a reserved seat, not a player.
func TestKeptSeatInTheLabel(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	size, players, reserved := k.state.Size, k.state.PlayerCount, k.state.ReservationCount
	k.expire()
	require.Equal(t, []int{7, 7, 1}, []int{size, players, reserved})
	require.Equal(t, []int{size, players, reserved}, []int{k.state.Size, k.state.PlayerCount, k.state.ReservationCount})
	row := k.state.GetPlayerByUserID(k.lost.GetUserId())
	require.NotNil(t, row)
	require.True(t, row.IsReservation)
	require.Equal(t, ReservationKindReconnect, row.ReservationKind)
}

// The player who comes back after the window takes their own seat.
func TestKeptSeatIsTakenBack(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	k.expire()
	allowed, _ := k.join(NewJoinMetadata(keptSeatPlayer(20, evr.TeamUnassigned)))
	require.False(t, allowed)
	allowed, reason := k.comeBack()
	require.True(t, allowed, reason)
	seat := &EvrMatchPresence{}
	require.NoError(t, json.Unmarshal([]byte(reason), seat))
	require.Equal(t, evr.TeamBlue, seat.RoleAlignment)
	require.Empty(t, k.state.reconnectReservations)
	require.Equal(t, 8, k.state.Size)

	// The game server lets go of the connection they had before: it is not their seat any more.
	k.serverSaysLeft(k.lost.EntrantID)
	require.Equal(t, 8, k.state.Size)
	require.Zero(t, k.openBlue())
}

// The game server's word frees the seat at once, and it is filled.
func TestKeptSeatIsFreedByTheGameServer(t *testing.T) {
	for _, afterWindow := range []bool{false, true} {
		t.Run(fmt.Sprintf("after the window %v", afterWindow), func(t *testing.T) {
			k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
			k.loseConnection()
			if afterWindow {
				k.expire()
			}
			k.serverSaysLeft(uuid.Must(uuid.NewV4()))
			require.Zero(t, k.openBlue(), "somebody else left")
			k.serverSaysLeft(k.lost.EntrantID)
			require.Equal(t, 1, k.openBlue())
			require.Nil(t, k.state.GetPlayerByUserID(k.lost.GetUserId()))
			allowed, reason := k.join(NewJoinMetadata(keptSeatPlayer(20, evr.TeamBlue)))
			require.True(t, allowed, reason)
			require.Equal(t, 4, k.state.CommittedRoleCount(evr.TeamBlue))

			// The seat is gone: the player who left does not make a fifth.
			allowed, _ = k.comeBack()
			require.False(t, allowed)
			require.Equal(t, 4, k.state.CommittedRoleCount(evr.TeamBlue))
		})
	}
}

// A crashed game goes silent, and the game server times it out long before it can be back. Its player has the whole window.
func TestTimedOutPlayerKeepsTheWindow(t *testing.T) {
	const timeout = rtapi.LobbyEntrantRemovedMessage_CODE_TIMEOUT
	for name, crash := range map[string]func(*keptSeatMatch){
		"after the connection here": func(k *keptSeatMatch) { k.loseConnection(); k.serverSays(k.lost.EntrantID, timeout) },
		"before it":                 func(k *keptSeatMatch) { k.serverSays(k.lost.EntrantID, timeout); k.loseConnection() },
	} {
		t.Run(name, func(t *testing.T) {
			k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
			crash(k)
			k.loop()
			allowed, _ := k.join(NewJoinMetadata(keptSeatPlayer(20, evr.TeamBlue)))
			require.False(t, allowed)
			allowed, reason := k.comeBack()
			require.True(t, allowed, reason)
			require.Equal(t, 4, k.state.RoleCount(evr.TeamBlue))

			// Who does not come back is gone when it ends, and not kept.
			k = newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
			crash(k)
			k.expire()
			require.Equal(t, 1, k.openBlue())
			require.Empty(t, k.state.reconnectReservations)
		})
	}

	// Later on there is no window left to wait for.
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	k.expire()
	k.serverSays(k.lost.EntrantID, timeout)
	require.Equal(t, 1, k.openBlue())
}

// Within the window, a player who left the game server still finds their way back while their seat is open.
func TestFreedSeatIsTakenBackWhileOpen(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	k.serverSaysLeft(k.lost.EntrantID)
	k.loop()
	require.Empty(t, k.nk.storageDelete, "the way back is there until the window ends")
	allowed, reason := k.comeBack()
	require.True(t, allowed, reason)
	require.Equal(t, 4, k.state.RoleCount(evr.TeamBlue))
	require.Empty(t, k.quits())
}

// A freed seat is no longer the player's to claim on top of a full lobby: their team has room, the lobby does not.
func TestFreedSeatIsNotCountedForItsPlayer(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	k.serverSaysLeft(k.lost.EntrantID)
	for i := range k.state.MaxSize - k.state.Size {
		p := keptSeatPlayer(30+i, evr.TeamSpectator)
		if i == 0 {
			p.RoleAlignment = evr.TeamModerator
		}
		k.state.presenceMap[p.GetSessionId()] = p
	}
	k.state.rebuildCache()
	require.Equal(t, 1, k.openBlue())
	require.Zero(t, k.state.OpenSlots())
	allowed, reason := k.comeBack()
	require.False(t, allowed)
	require.Equal(t, ErrJoinRejectReasonLobbyFull.Error(), reason)
	require.Equal(t, k.state.MaxSize, k.state.Size)
}

// The game server's word may come before the match hears that the connection here was lost. The seat waits for no second one.
func TestKeptSeatWhenTheWordComesFirst(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.serverSaysLeft(k.lost.EntrantID)
	require.Equal(t, 8, k.state.Size)
	k.loseConnection()
	require.Equal(t, 1, k.openBlue())
	k.expire()
	require.Equal(t, 1, k.openBlue())
	require.Empty(t, k.state.reconnectReservations)
}

// A report that never comes does not keep the seat for ever, only for longer than a match can be.
func TestKeptSeatHasACeiling(t *testing.T) {
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	k.expire()
	rr := k.state.reconnectReservations[k.lost.GetUserId()]
	require.NotNil(t, rr)
	left := time.Until(rr.Expiry)
	require.Greater(t, left, MaxPublicArenaRoundLengthSeconds*time.Second)
	require.Less(t, left, time.Hour)
	deleted := len(k.nk.storageDelete)

	k.expire()
	require.Equal(t, 1, k.openBlue())
	require.Empty(t, k.state.reconnectReservations)
	require.Len(t, k.nk.storageDelete, deleted, "the player may be on their way to another match by now")
	require.NotNil(t, k.logged("No word from the game server that the player left. Seat freed."))
}

// Without the feature, and in lobbies without teams to fill, a seat is held for the window and then given up.
func TestSeatIsGivenUpAfterTheWindow(t *testing.T) {
	for name, k := range map[string]*keptSeatMatch{
		"no features":    newKeptSeatMatch(t, evr.ModeArenaPublic),
		"other features": newKeptSeatMatch(t, evr.ModeCombatPublic, "server_mute"),
		"social":         newKeptSeatMatch(t, evr.ModeSocialPublic, FeatureResumeMatch),
		"private":        newKeptSeatMatch(t, evr.ModeArenaPrivate, FeatureResumeMatch),
	} {
		t.Run(name, func(t *testing.T) {
			k.T = t
			k.loseConnection()
			rr := k.state.reconnectReservations[k.lost.GetUserId()]
			require.NotNil(t, rr)
			require.InDelta(t, 60, time.Until(rr.Expiry).Seconds(), 5)
			k.serverSaysLeft(k.lost.EntrantID)
			k.loop()
			require.Equal(t, 1, k.state.ReservationCount, "the game server's word changes nothing")
			k.expire()
			require.Empty(t, k.state.reconnectReservations)
			require.Zero(t, k.state.ReservationCount)
			require.Equal(t, 7, k.state.Size)
			require.NotNil(t, k.logged("Reconnect reservation expired."))
			require.Len(t, k.nk.storageDelete, 1, "the way back")
		})
	}
}

// What the end of the window does to the player is the same with and without the feature, and happens once.
func TestKeptSeatEndsTheWindowAsBefore(t *testing.T) {
	outcome := func(features ...string) (string, *keptSeatMatch) {
		k := newKeptSeatMatch(t, evr.ModeArenaPublic, features...)
		k.loseConnection()
		require.Empty(t, k.quits())
		k.expire()
		return fmt.Sprintf("%d directives deleted, %v, %s", len(k.nk.storageDelete), k.quits(), k.state.participations[k.lost.GetUserId()].LeaveReason), k
	}
	before, _ := outcome()
	after, k := outcome(FeatureResumeMatch)
	require.Equal(t, before, after)
	require.Contains(t, after, string(LeaveReasonReservationExp))

	quits := k.quits()
	require.NotEmpty(t, quits)
	k.serverSaysLeft(k.lost.EntrantID)
	k.loop()
	require.Equal(t, quits, k.quits())
	require.Len(t, k.nk.storageDelete, 1)
}

// One line when a seat is kept past the window and one when the game server frees it.
func TestKeptSeatIsLogged(t *testing.T) {
	const kept, freed = "Game server still has the player. Seat kept.", "Game server says the player left. Seat freed."
	k := newKeptSeatMatch(t, evr.ModeArenaPublic, FeatureResumeMatch)
	k.loseConnection()
	require.Nil(t, k.logged(kept))
	k.expire()
	require.Nil(t, k.logged("Reconnect reservation expired."))
	require.Nil(t, k.logged(freed))
	k.serverSaysLeft(k.lost.EntrantID)
	for _, msg := range []string{kept, freed} {
		line := k.logged(msg)
		require.NotNil(t, line, msg)
		require.Equal(t, k.state.ID.UUID.String(), line.fields["mid"])
		require.Equal(t, evr.TeamBlue, line.fields["role_alignment"])
		require.Contains(t, line.fields, "held_s")
	}
}
