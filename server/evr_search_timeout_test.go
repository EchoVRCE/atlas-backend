package server

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/require"
)

func requireTimeoutAnswer(t *testing.T, done <-chan error, within time.Duration, who string) {
	t.Helper()
	select {
	case err := <-done:
		require.Error(t, err, "%s: the search ran out and the client is told nothing", who)
		require.Equal(t, Timeout, LobbyErrorCode(err), "%s: the answer is %v", who, err)
	case <-time.After(within):
		t.Fatalf("%s: the search did not end", who)
	}
}

// The ticket loop runs under lobbyFind's deadline, which is armed before the loop starts its own timer of
// the same length. Whichever fires first, the loop must return the timeout, or the client is not answered.
func TestSearchTimeout_TicketLoopReturnsTheTimeout(t *testing.T) {
	e := newSearchEnv(t, 0)
	silent := 0
	const searches = 40
	for range searches {
		s := e.player("runs out")
		p := e.params(s, 40*time.Millisecond)
		ctx, cancel := context.WithTimeoutCause(s.Context(), p.MatchmakingTimeout, ErrMatchmakingTimeout)
		if err := e.env.ep.lobbyMatchMakeWithFallback(ctx, e.logger, s, p, nil); err == nil {
			silent++
		}
		cancel()
	}
	require.Zero(t, silent, "%d of %d searches ran out and returned no error: their players are told nothing", silent, searches)

	// A cancelled search still ends without an answer: the player asked for it.
	s := e.player("cancels")
	ctx, cancel := context.WithTimeoutCause(s.Context(), time.Minute, ErrMatchmakingTimeout)
	cancel()
	require.NoError(t, e.env.ep.lobbyMatchMakeWithFallback(ctx, e.logger, s, e.params(s, time.Minute), nil))
}

// The matchmaker has taken the ticket and the player has been sent the match when the time runs out: the
// search has its answer.
func TestSearchTimeout_PlayerBeingJoinedIsNotToldTheTimeout(t *testing.T) {
	e := newSearchEnv(t, 0)
	s := e.player("matched")
	params, _ := LoadParams(s.Context())
	params.MatchLifecycle = NewPlayerMatchLifecycle(e.logger)
	p := e.params(s, 600*time.Millisecond)
	ctx, cancel := context.WithTimeoutCause(s.Context(), p.MatchmakingTimeout, ErrMatchmakingTimeout)
	defer cancel()
	time.Sleep(50 * time.Millisecond) // the loop's own timer starts after the deadline is armed
	done := make(chan error, 1)
	go func() { done <- e.env.ep.lobbyMatchMakeWithFallback(ctx, e.logger, s, p, nil) }()
	require.Eventually(t, func() bool { return len(e.tickets(s)) == 1 }, 500*time.Millisecond, time.Millisecond)

	e.env.mm.Remove(e.tickets(s))
	require.NoError(t, params.MatchLifecycle.TransitionTo(StateJoining, "match found, joining"))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the search did not end")
	}
}

// A party whose time runs out while it still waits for its members is answered too.
func TestSearchTimeout_TimeoutDuringPartyFormation(t *testing.T) {
	f := newFormationParty(t)
	ctx, cancel := context.WithTimeoutCause(context.Background(), 100*time.Millisecond, ErrMatchmakingTimeout)
	defer cancel()
	err := f.pipeline.lobbyMatchMakeWithFallback(ctx, f.logger, f.leaderSession, f.leaderParams, f.lobbyGroup)
	require.ErrorIs(t, err, ErrMatchmakingTimeout, "the leader is told nothing")
}

// The whole find: from the menu, and from a lobby, where the find pauses three seconds before it searches.
func TestSearchTimeout_FindThatRunsOutIsAnswered(t *testing.T) {
	e := newFindEnv(t)
	menu, lobby, short := e.finder("menu"), e.finder("lobby"), e.finder("short")

	fromLobby := func(s *sessionWS, timeout time.Duration) *LobbySessionParameters {
		p := e.params(s, timeout)
		p.CurrentMatchID = MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"}
		return p
	}
	requireTimeoutAnswer(t, e.find(menu, e.params(menu, 1500*time.Millisecond)), 10*time.Second, "from the menu")
	requireTimeoutAnswer(t, e.find(short, fromLobby(short, 1500*time.Millisecond)), 10*time.Second, "from a lobby, out of time in the pause")
	requireTimeoutAnswer(t, e.find(lobby, fromLobby(lobby, 4500*time.Millisecond)), 10*time.Second, "from a lobby")
}
