package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// partyGroup puts the players into one party group, the first as its leader, as earlier finds of theirs
// left them.
func (e *searchEnv) partyGroup(name string, members ...*sessionWS) {
	e.t.Helper()
	for i, s := range members {
		group, isLeader, err := JoinPartyGroup(s, name, MatchID{})
		require.NoError(e.t, err)
		require.Equal(e.t, i == 0, isLeader, "leadership of member %d", i)
		if i == 0 {
			// The tracker's join event makes the party's creator its first member and leader.
			group.ph.Join([]*Presence{{
				ID: PresenceID{SessionID: s.id, Node: "testnode"}, UserID: s.userID, Meta: PresenceMeta{Username: s.Username()},
			}})
		}
	}
	// A member waits 0.4 s for the leader here, where the server waits 60 s.
	e.env.ep.partyFormationTimeout = 600 * time.Millisecond
	e.env.ep.partyFormationPollInterval = 20 * time.Millisecond
	e.env.ep.pollFollowInterval = 20 * time.Millisecond
	e.env.ep.pollFollowMaxDuration = 400 * time.Millisecond
}

func (e *searchEnv) groupParams(s *sessionWS, name string) *LobbySessionParameters {
	p := e.params(s, 30*time.Second)
	p.PartyGroupName = name
	return p
}

// sameTicket is the one ticket that carries both players, or "".
func (e *searchEnv) sameTicket(a, b *sessionWS) string {
	ta, tb := e.tickets(a), e.tickets(b)
	if len(ta) == 1 && len(tb) == 1 && ta[0] == tb[0] {
		return ta[0]
	}
	return ""
}

// A party member who has waited long enough for the leader is released to search alone. While the party
// searches with them they hold no second ticket: both could be put into one match. The same when the
// member was released first and the leader presses Find after that.
func TestPartyTicket_MemberIsOnOneTicket(t *testing.T) {
	for _, tc := range []struct {
		name        string
		memberFirst bool
	}{
		{"released while the party searches", false},
		{"released before the leader searches", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFindEnv(t)
			leader, member := e.finder("leader"), e.finder("member")
			e.partyGroup("friends", leader, member)

			released := func() bool {
				return e.logs.FilterMessage("Follower cannot join leader's match, releasing to independent matchmaking").Len() == 1
			}
			if tc.memberFirst {
				e.find(member, e.groupParams(member, "friends"))
				require.Eventually(t, func() bool { return len(e.tickets(member)) == 1 }, 5*time.Second, 5*time.Millisecond, "the released member has no ticket")
				e.find(leader, e.groupParams(leader, "friends"))
			} else {
				e.find(leader, e.groupParams(leader, "friends"))
				time.Sleep(100 * time.Millisecond)
				e.find(member, e.groupParams(member, "friends"))
				require.Eventually(t, func() bool { return e.sameTicket(leader, member) != "" }, 5*time.Second, 5*time.Millisecond, "the party has no ticket")
			}

			// Every search renews its ticket once a second here.
			for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(3 * time.Millisecond) {
				require.LessOrEqual(t, len(e.tickets(member)), 1, "live tickets of the party member")
			}
			require.True(t, released(), "fixture: the member was never released")
			require.Eventually(t, func() bool { return e.sameTicket(leader, member) != "" }, 2*time.Second, 5*time.Millisecond, "the party's ticket has lost the member")
		})
	}
}
