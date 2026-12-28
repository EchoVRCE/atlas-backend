package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	nkruntime "github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	uberatomic "go.uber.org/atomic"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// joinGateRegistry has some matches, each of which decides on its joins with the real MatchJoinAttempt.
type joinGateRegistry struct {
	*mockFollowMatchRegistry
	mu      sync.Mutex
	matches map[uuid.UUID]*keptSeatMatch
	joins   map[uuid.UUID]int // the attempts that reached the match
}

func (r *joinGateRegistry) GetMatch(_ context.Context, id string) (*api.Match, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.matches[MatchIDFromStringOrNil(id).UUID]
	if !ok {
		return nil, "", ErrMatchNotFound
	}
	return &api.Match{MatchId: id, Label: wrapperspb.String(k.state.GetLabel())}, "", nil
}

func (r *joinGateRegistry) JoinAttempt(ctx context.Context, id uuid.UUID, _ string, _, _ uuid.UUID, _ string, _ int64, _ map[string]string, _, _, _ string, metadata map[string]string) (bool, bool, bool, string, string, []*MatchPresence) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.joins[id]++
	k, meta := r.matches[id], &EntrantMetadata{}
	if err := meta.FromMatchMetadata(metadata); err != nil {
		return true, false, false, err.Error(), "", nil
	}
	state, allowed, reason := k.m.MatchJoinAttempt(ctx, k.logger, nil, k.nk, &reconnectTestDispatcher{}, k.tick, k.state, meta.Presence, metadata)
	k.state = state.(*MatchLabel)
	return true, allowed, allowed, reason, k.state.GetLabel(), nil
}

// fullMatchEnv is players whose games ask to join a match by its ID, from the request to the answer, on the test database.
type fullMatchEnv struct {
	*searchEnv
	registry *joinGateRegistry
	metrics  *recordingMetrics
	posts    atomic.Int32 // to the guild's error channel
}

func newFullMatchEnv(t *testing.T) *fullMatchEnv {
	t.Helper()
	e := &fullMatchEnv{searchEnv: newFindEnv(t), metrics: newRecordingMetrics(), registry: &joinGateRegistry{
		mockFollowMatchRegistry: newMockFollowMatchRegistry(), matches: map[uuid.UUID]*keptSeatMatch{}, joins: map[uuid.UUID]int{},
	}}
	e.env.ep.nk.matchRegistry, e.env.ep.nk.metrics = e.registry, e.metrics
	e.env.ep.lobbyErrorAudit = func(context.Context, string, string) error {
		e.posts.Add(1)
		return nil
	}
	return e
}

// full is a public match with four players on each team.
func (e *fullMatchEnv) full(mode evr.Symbol, features ...string) *keptSeatMatch {
	e.t.Helper()
	k := newKeptSeatMatch(e.t, mode, features...)
	noPing := false
	ServiceSettingsUpdate(&ServiceSettingsData{Matchmaking: GlobalMatchmakingSettings{RequirePreMatchPing: &noPing}})
	groupID := e.groupID
	k.state.ID = MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"}
	k.state.GroupID, k.state.GameServer.SessionID = &groupID, e.serverSID
	k.state.rebuildCache()
	e.registry.matches[k.state.ID.UUID] = k
	return k
}

var fullMatchTestAccount atomic.Uint64

func (e *fullMatchEnv) client(name string) *sessionWS {
	e.t.Helper()
	s := e.finder(name)
	params, _ := LoadParams(s.Context())
	params.xpID = evr.EvrId{PlatformCode: 4, AccountId: 700000 + fullMatchTestAccount.Add(1)}
	params.lastMatchmakingError = uberatomic.NewError(nil)
	return s
}

// asks is one ask of the client's game to join the match, and what the game is told.
func (e *fullMatchEnv) asks(s *sessionWS, k *keptSeatMatch, role int) evr.Message {
	e.t.Helper()
	params, _ := LoadParams(s.Context())
	require.NoError(e.t, e.env.ep.lobbySessionRequest(s.Context(), e.logger, s, &evr.LobbyJoinSessionRequest{
		LobbyID: k.state.ID.UUID, Entrants: []evr.Entrant{{EvrID: params.xpID, Role: int8(role)}},
	}))
	return e.told(s)
}

// told is the next answer that the client's game is sent.
func (e *fullMatchEnv) told(s *sessionWS) evr.Message {
	e.t.Helper()
	for {
		select {
		case payload := <-s.outgoingCh:
			messages, err := evr.ParsePacket(payload)
			require.NoError(e.t, err)
			for _, m := range messages {
				switch m.(type) {
				case *evr.LobbySessionFailurev4, *evr.LobbySessionSuccessv5:
					return m
				}
			}
		case <-time.After(20 * time.Second):
			e.t.Fatal("the game was not answered")
		}
	}
}

func (e *fullMatchEnv) requireFull(answer evr.Message) *evr.LobbySessionFailurev4 {
	e.t.Helper()
	failure, ok := answer.(*evr.LobbySessionFailurev4)
	require.True(e.t, ok, "expected a refusal, got %T", answer)
	require.Equal(e.t, evr.LobbySessionFailure_ServerIsFull, failure.ErrorCode, failure.Message)
	return failure
}

func (e *fullMatchEnv) requireIn(answer evr.Message, s *sessionWS, k *keptSeatMatch) {
	e.t.Helper()
	require.IsType(e.t, &evr.LobbySessionSuccessv5{}, answer, "%v", answer)
	require.Contains(e.t, k.state.presenceMap, s.id.String())
}

func (e *fullMatchEnv) joins(k *keptSeatMatch) int {
	e.registry.mu.Lock()
	defer e.registry.mu.Unlock()
	return e.registry.joins[k.state.ID.UUID]
}

// passes is time going by, for what the session was refused.
func passes(s *sessionWS, d time.Duration) {
	params, _ := LoadParams(s.Context())
	params.fullMatches.mu.Lock()
	defer params.fullMatches.mu.Unlock()
	for i := range params.fullMatches.kept {
		k := &params.fullMatches.kept[i]
		k.at, k.posted = k.at.Add(-d), k.posted.Add(-d)
	}
}

// A game that asks for one full match 500 times in a minute, as one did, costs a join every three seconds and one post, and is
// told the same thing every time.
func TestRepeatedJoinOfAFullMatchIsAnsweredFromMemory(t *testing.T) {
	e := newFullMatchEnv(t)
	k, s := e.full(evr.ModeArenaPublic), e.client("follower")

	const asks, apart = 500, 120 * time.Millisecond
	first := e.requireFull(e.asks(s, k, evr.TeamUnassigned))
	for range asks - 1 {
		passes(s, apart)
		require.Equal(t, first, e.requireFull(e.asks(s, k, evr.TeamUnassigned)))
	}

	require.LessOrEqual(t, e.joins(k), 20, "joins that reached the match")
	require.GreaterOrEqual(t, e.joins(k), 18, "the match is asked again after every window")
	require.EqualValues(t, e.joins(k), e.metrics.count("lobby_authorization"), "authorizations")
	require.EqualValues(t, asks-e.joins(k), e.metrics.count("lobby_join_full_repeat"))
	require.Never(t, func() bool { return e.posts.Load() > 1 }, 300*time.Millisecond, 20*time.Millisecond, "posts to the error channel")
	require.EqualValues(t, 1, e.posts.Load())

	passes(s, fullMatchPostEvery)
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))
	require.Eventually(t, func() bool { return e.posts.Load() == 2 }, 5*time.Second, 10*time.Millisecond, "a minute later it is posted again")
}

// A seat that opens is taken by the first join after the window, not by an ask inside it.
func TestSeatThatOpensIsTakenByTheNextRealJoin(t *testing.T) {
	e := newFullMatchEnv(t)
	k, s := e.full(evr.ModeArenaPublic), e.client("follower")
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))

	k.leave(nkruntime.PresenceReasonLeave)
	passes(s, fullMatchAnswerKeep-time.Second)
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))
	require.Equal(t, 1, e.joins(k), "inside the window the match is not asked")

	passes(s, time.Second)
	e.requireIn(e.asks(s, k, evr.TeamUnassigned), s, k)
	require.Equal(t, 2, e.joins(k))
}

// A client that was refused and then seated by another way in, with its game asking on, is sent its grant again and not the old
// refusal. The minute between posts is not started anew.
func TestSeatedClientIsNotToldTheMatchIsFull(t *testing.T) {
	e := newFullMatchEnv(t)
	k, s := e.full(evr.ModeArenaPublic), e.client("follower")
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))

	k.leave(nkruntime.PresenceReasonLeave)
	presence, err := EntrantPresenceFromSession(s, uuid.Nil, evr.TeamUnassigned, NewDefaultRating(), e.groupID.String(), 0, "")
	require.NoError(t, err)
	label, err := MatchLabelByID(context.Background(), e.env.ep.nk, k.state.ID)
	require.NoError(t, err)
	require.NoError(t, e.env.ep.LobbyJoinEntrants(e.logger, label, presence))
	grant := e.told(s)
	e.requireIn(grant, s, k)

	require.Equal(t, grant, e.asks(s, k, evr.TeamUnassigned))

	params, _ := LoadParams(s.Context())
	require.False(t, params.fullMatches.refused(k.state.ID.UUID, evr.TeamUnassigned, ErrJoinRejectReasonLobbyFull, time.Now()))
}

// A join directive can send a join to a team that is full while the other has room. It is good for one join: the next is for
// the role that the game asks for, and is not answered with the refusal of the other.
func TestRefusalOfADirectedRoleIsNotForTheRoleAskedFor(t *testing.T) {
	e := newFullMatchEnv(t)
	k, s := e.full(evr.ModeArenaPublic), e.client("follower")
	for _, p := range k.state.presenceMap {
		if p.RoleAlignment == evr.TeamOrange {
			k.lost = p
		}
	}
	k.leave(nkruntime.PresenceReasonLeave)

	ctx, nk, userID := context.Background(), e.env.ep.nk, s.userID.String()
	require.NoError(t, StoreJoinDirective(ctx, nk, userID, &JoinDirective{MatchID: k.state.ID, Role: "blue"}))
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))
	require.Eventually(t, func() bool {
		_, err := LoadJoinDirective(ctx, nk, userID)
		return status.Code(err) == codes.NotFound
	}, 5*time.Second, 10*time.Millisecond, "the directive is used up")

	e.requireFull(e.asks(s, k, evr.TeamBlue))
	require.Equal(t, 1, e.joins(k), "blue is what was refused")
	e.requireIn(e.asks(s, k, evr.TeamUnassigned), s, k)
	require.Equal(t, evr.TeamOrange, k.state.presenceMap[s.id.String()].RoleAlignment)
}

// The answer is for the client that was refused, for the match and the role that it asked for.
func TestFullMatchAnswerIsForOneClientMatchAndRole(t *testing.T) {
	e := newFullMatchEnv(t)
	k, s := e.full(evr.ModeArenaPublic), e.client("follower")
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))
	e.requireFull(e.asks(s, k, evr.TeamUnassigned))
	require.Equal(t, 1, e.joins(k))

	t.Run("another client", func(t *testing.T) {
		e.requireFull(e.asks(e.client("other"), k, evr.TeamUnassigned))
		require.Equal(t, 2, e.joins(k))
	})
	t.Run("the stands", func(t *testing.T) {
		e.requireIn(e.asks(s, k, evr.TeamSpectator), s, k)
	})
	t.Run("another match, of another mode", func(t *testing.T) {
		combat, c := e.full(evr.ModeCombatPublic), e.client("combat")
		e.requireFull(e.asks(c, k, evr.TeamUnassigned))
		combat.leave(nkruntime.PresenceReasonLeave)
		e.requireIn(e.asks(c, combat, evr.TeamUnassigned), c, combat)
	})
}

// A lost player's seat is kept: the others are told that the match is full, and the player gets back in at once.
func TestLostPlayerGetsBackInWhileOthersAreToldFull(t *testing.T) {
	e := newFullMatchEnv(t)
	k, other, back := e.full(evr.ModeArenaPublic, FeatureResumeMatch), e.client("other"), e.client("lost")

	// The player who is lost is the one who comes back.
	params, _ := LoadParams(back.Context())
	k.lost.UserID, k.lost.EvrID = back.userID, params.xpID
	k.state.participations[k.lost.GetUserId()] = &PlayerParticipation{UserID: k.lost.GetUserId(), Team: BlueTeam}
	k.state.rebuildCache()

	e.requireFull(e.asks(other, k, evr.TeamUnassigned))
	k.loseConnection()
	passes(other, fullMatchAnswerKeep)
	e.requireFull(e.asks(other, k, evr.TeamUnassigned))
	require.Equal(t, 2, e.joins(k), "the kept seat was refused by the match itself")
	e.requireFull(e.asks(other, k, evr.TeamUnassigned))
	require.Equal(t, 2, e.joins(k))

	e.requireIn(e.asks(back, k, evr.TeamUnassigned), back, k)
	require.Equal(t, evr.TeamBlue, k.state.presenceMap[back.id.String()].RoleAlignment)
}

// What the client is told is worded as it was, and is a full match's refusal alone.
func TestFullMatchIsToldFromOtherRefusals(t *testing.T) {
	full := fmt.Errorf("lobbyJoin: %w", fmt.Errorf("failed to join match: %w", fmt.Errorf("%w: %w", LobbyErrJoinNotAllowed, ErrJoinRejectReasonLobbyFull)))
	require.EqualError(t, full, "lobbyJoin: failed to join match: server is full: join not allowed: lobby full")

	for _, tc := range []struct {
		name string
		err  error
		kept bool
	}{
		{"full", full, true},
		{"no reason", LobbyErrJoinNotAllowed, false},
		{"reservation violated", NewLobbyError(ServerIsFull, ErrJoinRejectReasonReservationViolated.Error()), false},
		{"team not assigned", fmt.Errorf("%w: %s", LobbyErrJoinNotAllowed, ErrJoinRejectReasonFailedToAssignTeam), false},
		{"closed", LobbyErrMatchClosed, false},
		{"suspended", ErrSuspended, false},
		{"no such match", LobbyErrMatchNotFound, false},
		{"another error", errors.New("failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFailureSendEnv(t)
			var posts atomic.Int32
			e.p.lobbyErrorAudit = func(context.Context, string, string) error { posts.Add(1); return nil }
			e.p.nk.metrics = newRecordingMetrics()
			params, _ := LoadParams(e.session.Context())
			params.lastMatchmakingError = uberatomic.NewError(nil)
			request := &evr.LobbyJoinSessionRequest{LobbyID: uuid.Must(uuid.NewV4())}

			for range 2 {
				e.p.answerLobbySessionRequestError(e.session.Context(), loggerForTest(t), e.session, request, request, &LobbySessionParameters{}, tc.err)
			}
			told := e.failures(t, 200*time.Millisecond)
			require.Len(t, told, 2, "every refusal is answered")
			require.Equal(t, tc.err, params.lastMatchmakingError.Load())

			if !tc.kept {
				require.NoError(t, params.fullMatches.answer(request, time.Now()))
				require.EqualValues(t, 2, posts.Load())
				return
			}
			require.EqualValues(t, 1, posts.Load())

			// There is no storage here, so an answer means that none was read.
			require.NoError(t, e.p.lobbySessionRequest(e.session.Context(), loggerForTest(t), e.session, request))
			again := e.failures(t, 200*time.Millisecond)
			require.Len(t, again, 1)
			require.Equal(t, told[0], again[0])
		})
	}
}

// What is kept has a fixed size, whatever a client asks for, and one client's asks do not push out another's.
func TestFullMatchRefusalsAreBounded(t *testing.T) {
	now := time.Now()
	ask := func(role int) *evr.LobbyJoinSessionRequest {
		return &evr.LobbyJoinSessionRequest{LobbyID: uuid.Must(uuid.NewV4()), Entrants: []evr.Entrant{{Role: int8(role)}}}
	}

	const clients, matches = 1000, 50
	sessions := make([]SessionParameters, clients)
	last := make([][]*evr.LobbyJoinSessionRequest, clients)
	for range matches {
		for i := range sessions {
			request := ask(-1)
			require.True(t, sessions[i].fullMatches.refused(request.LobbyID, -1, ErrJoinRejectReasonLobbyFull, now), "each match is posted once")
			require.False(t, sessions[i].fullMatches.refused(request.LobbyID, -1, ErrJoinRejectReasonLobbyFull, now))
			last[i] = append(last[i], request)
		}
	}
	for i := range sessions {
		for n, request := range last[i] {
			kept := sessions[i].fullMatches.answer(request, now) != nil
			require.Equal(t, n >= matches-fullMatchesKept, kept, "client %d, match %d", i, n)
			require.NoError(t, sessions[i].fullMatches.answer(request, now.Add(fullMatchAnswerKeep)))
		}
	}

	t.Run("one post for a match, whatever the role", func(t *testing.T) {
		r, blue := &fullMatchRefusals{}, ask(evr.TeamBlue)
		require.True(t, r.refused(blue.LobbyID, evr.TeamBlue, ErrJoinRejectReasonLobbyFull, now))
		require.False(t, r.refused(blue.LobbyID, evr.TeamOrange, ErrJoinRejectReasonLobbyFull, now))
		require.False(t, r.refused(blue.LobbyID, evr.TeamBlue, ErrJoinRejectReasonLobbyFull, now.Add(fullMatchPostEvery-time.Millisecond)))
		require.True(t, r.refused(blue.LobbyID, evr.TeamOrange, ErrJoinRejectReasonLobbyFull, now.Add(fullMatchPostEvery)))
	})
}
