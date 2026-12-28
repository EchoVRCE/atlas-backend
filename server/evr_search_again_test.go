package server

import (
	"testing"
	"time"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// One player is in the matchmaker once. A player who stops a search and starts it again within the two
// seconds in which the server watches for the stop, or whose game sends the find twice, has one search:
// the new one. Two tickets of one player can meet in one match.
func TestSearchAgain_LeavesOneSearch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stop  bool
		again time.Duration
	}{
		{"stopped, started again after 0.3 s", true, 300 * time.Millisecond},
		{"stopped, started again after 1.5 s", true, 1500 * time.Millisecond},
		{"the request sent twice", false, 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFindEnv(t)
			s := e.finder("again")
			first := e.find(s, e.params(s, 30*time.Second))
			require.Eventually(t, func() bool { return len(e.tickets(s)) == 1 }, 5*time.Second, 5*time.Millisecond, "the first search has no ticket")

			if tc.stop {
				require.NoError(t, e.env.ep.lobbyPendingSessionCancel(s.Context(), e.logger, s, &evr.LobbyPendingSessionCancel{}))
			}
			time.Sleep(tc.again)
			p := e.params(s, 30*time.Second)
			second := e.find(s, p)

			// Every search renews its ticket once a second here.
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				require.LessOrEqual(t, len(e.tickets(s)), 1, "live tickets of one player")
			}
			select {
			case err := <-first:
				require.NoError(t, err, "the search that was replaced must not be answered: the client would take it for the new one's end")
			default:
				t.Error("the first search still runs beside the second")
			}
			select {
			case err := <-second:
				t.Fatalf("the second search ended by itself: %v", err)
			default:
			}
			require.Eventually(t, func() bool { return len(e.tickets(s)) == 1 }, 2*time.Second, 5*time.Millisecond, "the second search has no ticket")
			require.True(t, e.onSearchStream(s, p), "the second search is not on the matchmaking stream")
		})
	}
}
