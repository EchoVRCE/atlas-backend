package server

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/require"
)

// A player who joins or leaves a searching party does not stop its search until the next fallback round
// (15 seconds). The change must take the old ticket away, and the leader's loop file the new party's at
// once. The loop here runs with the server's normal round of 15 seconds, so a ticket that is back within
// two seconds did not wait for it.
func TestPartyChange_SearchIsBackAtOnceAfterAMemberJoinsOrLeaves(t *testing.T) {
	third := &Presence{
		ID:     PresenceID{SessionID: uuid.FromStringOrNil("00000000-0000-0000-0000-0000000000a3"), Node: "testnode"},
		UserID: uuid.FromStringOrNil("00000000-0000-0000-0000-0000000000b3"),
		Meta:   PresenceMeta{Username: "third"},
	}
	for _, c := range []struct {
		name   string
		change func(t *testing.T, f *multiMatchParty, member *Presence)
		want   func(leader, member, third string) []string // the sessions on the ticket after the change
	}{
		{"somebody joins", func(t *testing.T, f *multiMatchParty, _ *Presence) {
			ok, err := f.ph.JoinRequest(third)
			require.NoError(t, err)
			require.True(t, ok)
		}, func(leader, member, third string) []string { return []string{leader, member, third} }},
		{"a member leaves", func(t *testing.T, f *multiMatchParty, member *Presence) {
			f.ph.Leave([]*Presence{member})
		}, func(leader, _, _ string) []string { return []string{leader} }},
		{"the leader removes a member", func(t *testing.T, f *multiMatchParty, member *Presence) {
			require.NoError(t, f.ph.Remove(f.leaderSession.id.String(), f.ph.Node, f.ph.members.List()[1].UserPresence))
		}, func(leader, _, _ string) []string { return []string{leader} }},
	} {
		run := func(t *testing.T, tablet bool) {
			f := newMultiMatchParty(t)
			f.ph.streamManager = testStreamManager{}
			f.lobbyGroup.tablet = tablet
			leaderSID, memberSID := f.leaderSession.id.String(), f.memberSession.id.String()
			member := f.ph.members.List()[1].Presence
			for _, p := range []*Presence{member, third} {
				// Who joins a party group has pressed Find; its ticket carries nobody who has not.
				f.tracker.Track(context.Background(), p.ID.SessionID, f.leaderParams.MatchmakingStream(), p.UserID, PresenceMeta{})
			}
			before, stop := f.runLeaderLoop(t, 100*time.Millisecond)
			require.Len(t, before, 1, "the party searches on one ticket")

			changed := time.Now()
			c.change(t, f, member)

			want := c.want(leaderSID, memberSID, third.GetSessionId())
			slices.Sort(want)
			var tickets map[string][]string
			for time.Since(changed) < 2*time.Second {
				if tickets = f.sessionLiveTickets(leaderSID); len(tickets) > 0 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			require.Len(t, tickets, 1, "the search did not come back within 2 s of the change")
			// Whatever else the change sets off has happened by now: still one ticket, with the party as it is.
			time.Sleep(200 * time.Millisecond)
			tickets = f.sessionLiveTickets(leaderSID)
			require.Len(t, tickets, 1)
			for ticket, sessions := range tickets {
				require.NotEqual(t, before[0], ticket, "the old party's ticket is gone")
				slices.Sort(sessions)
				require.Equal(t, want, sessions)
			}
			if !slices.Contains(want, memberSID) {
				require.Empty(t, f.sessionLiveTickets(memberSID), "who left the party is on none of its tickets")
			}
			stop()
			require.Empty(t, f.sessionLiveTickets(leaderSID), "no ticket is left behind when the search ends")
		}
		t.Run(c.name+" a party group", func(t *testing.T) { run(t, false) })
		t.Run(c.name+" a tablet party", func(t *testing.T) { run(t, true) })
	}
}

// Nothing is signalled when there was no ticket to cancel (the leader's next search would begin with a
// second submit), nor when the lead goes to another member (the loop that searches is the old leader's,
// who may not file for the party any more).
func TestPartyChange_NoSignalWithoutASearchOrToAnOldLeader(t *testing.T) {
	signalled := func(f *multiMatchParty) bool {
		select {
		case <-f.lobbyGroup.TicketRebuildCh():
			return true
		default:
			return false
		}
	}

	f := newMultiMatchParty(t)
	f.ph.Leave([]*Presence{f.ph.members.List()[1].Presence})
	require.False(t, signalled(f), "no ticket was cancelled, so none is to be rebuilt")

	f = newMultiMatchParty(t)
	leader, node := f.leaderSession.id.String(), f.ph.Node
	_, _, err := f.ph.MatchmakerAdd(leader, node, "*", 2, 2, 1, nil, nil)
	require.NoError(t, err)
	require.NoError(t, f.ph.Promote(leader, node, f.ph.members.List()[1].UserPresence))
	require.Empty(t, f.liveTickets(), "a new leader cancels the old one's ticket")
	require.False(t, signalled(f), "the old leader's loop is not to file for the party")
}

// Somebody joins a searching party group. The search is back at once, without the new member as long as they have not
// pressed Find, and with them once they have.
func TestPartyChange_AJoinerIsOnTheTicketOnceTheySearch(t *testing.T) {
	f := newMultiMatchParty(t)
	f.ph.streamManager = testStreamManager{}
	leaderSID, memberSID := f.leaderSession.id.String(), f.memberSession.id.String()
	onStream := func(p *Presence) {
		f.tracker.Track(context.Background(), p.ID.SessionID, f.leaderParams.MatchmakingStream(), p.UserID, PresenceMeta{})
	}
	onStream(f.ph.members.List()[1].Presence)
	before, stop := f.runLeaderLoop(t, 100*time.Millisecond)
	defer stop()
	require.Len(t, before, 1)

	carries := func(within time.Duration, want ...string) bool {
		slices.Sort(want)
		for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if tickets := f.sessionLiveTickets(leaderSID); len(tickets) == 1 {
				for ticket, sessions := range tickets {
					slices.Sort(sessions)
					if ticket != before[0] && slices.Equal(sessions, want) {
						return true
					}
				}
			}
		}
		return false
	}
	joiner := &Presence{
		ID:     PresenceID{SessionID: uuid.Must(uuid.NewV4()), Node: "testnode"},
		UserID: uuid.Must(uuid.NewV4()),
		Meta:   PresenceMeta{Username: "joiner"},
	}
	ok, err := f.ph.JoinRequest(joiner)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, carries(5*time.Second, leaderSID, memberSID), "the search is not back at once with those who search")

	// The joiner presses Find: on the stream, then the late arrival's rebuild (lobbyFind).
	onStream(joiner)
	f.pipeline.cancelTicketForLateArrival(context.Background(), f.logger, &sessionWS{id: joiner.ID.SessionID, pipeline: f.leaderSession.pipeline}, f.memberParams, f.lobbyGroup)
	require.True(t, carries(5*time.Second, leaderSID, memberSID, joiner.GetSessionId()), "the joiner searches and is not on the party's ticket")
}
