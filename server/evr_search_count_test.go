package server

import (
	"context"
	"testing"
	"time"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// A search that is over gives its place back: a player whose find ran out, or was refused, is not
// counted as searching while they still look at the search screen.
func TestSearchCount_SearchThatEndedIsNotCounted(t *testing.T) {
	e := newFindEnv(t)
	ctx := context.Background()

	runsOut := e.finder("runs out")
	p := e.params(runsOut, 1500*time.Millisecond)
	done := e.find(runsOut, p)
	require.Eventually(t, func() bool { return e.onSearchStream(runsOut, p) }, 5*time.Second, 5*time.Millisecond, "the search never started")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the search did not end")
	}
	require.False(t, e.onSearchStream(runsOut, p), "the search ran out and its player still counts as searching")

	refused := e.finder("refused")
	state := NewEarlyQuitPlayerState()
	state.ModeratorPenaltyUntil = time.Now().Add(30 * time.Minute).Unix()
	require.NoError(t, StorableWrite(ctx, e.env.ep.nk, refused.userID.String(), state))
	p = e.params(refused, 20*time.Second)
	select {
	case err := <-e.find(refused, p):
		require.Equal(t, ServerIsLocked, LobbyErrorCode(err), "the locked out player's find: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the locked out player's find was not refused")
	}
	require.False(t, e.onSearchStream(refused, p), "the find was refused and its player still counts as searching")

	require.Zero(t, e.tracker.CountByStream(p.MatchmakingStream()), "players on the guild's matchmaking stream")
	require.Equal(t, evr.ModeArenaPublic, p.Mode)
}
