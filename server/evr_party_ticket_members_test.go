package server

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The leader presses Find and a member of the party group does not. When the wait for the party has run
// out, the ticket goes in with the leader alone. A member who presses Find later is put on it, and is
// taken off it again when their own find ends.
func TestPartyTicket_MemberWhoDidNotSearchIsNotOnTheTicket(t *testing.T) {
	f := newFormationParty(t)
	f.pipeline.partyFormationTimeout = 200 * time.Millisecond
	config := NewConfig(loggerForTest(t))
	config.Matchmaker.IntervalSec = 1
	config.Matchmaker.MaxIntervals = 2
	f.pipeline.config = config
	leaderSID, memberSID := f.leaderSession.id.String(), f.memberSession.id.String()

	// carried waits until the leader's one ticket carries exactly these sessions.
	carried := func(want ...string) bool {
		slices.Sort(want)
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			for _, sessions := range f.sessionLiveTickets(leaderSID) {
				slices.Sort(sessions)
				if slices.Equal(sessions, want) {
					return true
				}
			}
		}
		return false
	}

	// lastLogs is what the leader's search did last, for a failure's message.
	lastLogs := func() (out []string) {
		all := f.logs.All()
		for _, entry := range all[max(0, len(all)-6):] {
			out = append(out, fmt.Sprintf("%dms ago: %s", time.Since(entry.Time).Milliseconds(), entry.Message))
		}
		return out
	}

	_, stop := f.runLeaderLoop(t, 0)
	require.Equal(t, 1, f.logs.FilterMessage("Formation timeout -- submitting ticket with ready members").Len())
	for end := time.Now().Add(2500 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		require.Empty(t, f.sessionLiveTickets(memberSID), "a member who did not press Find is on the party's ticket")
	}
	require.True(t, carried(leaderSID), "the leader's ticket; %q", lastLogs())

	// The member presses Find: on the stream, then the late arrival's rebuild (lobbyFind).
	require.NoError(t, JoinMatchmakingStream(f.logger, f.memberSession, f.memberParams))
	f.pipeline.cancelTicketForLateArrival(context.Background(), f.logger, f.memberSession, f.memberParams, f.lobbyGroup)
	require.True(t, carried(leaderSID, memberSID), "the member pressed Find and is not on the party's ticket; %q", lastLogs())

	// Their find ends without a match.
	require.NoError(t, LeaveMatchmakingStream(f.logger, f.memberSession))
	require.True(t, carried(leaderSID), "the member's find is over and the party's ticket still carries them; %q", lastLogs())
	stop()
}
