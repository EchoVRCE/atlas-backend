package server

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

func (e *searchEnv) lockOut(s *sessionWS) {
	e.t.Helper()
	state := NewEarlyQuitPlayerState()
	state.ModeratorPenaltyUntil = time.Now().Add(30 * time.Minute).Unix()
	require.NoError(e.t, StorableWrite(context.Background(), e.env.ep.nk, s.userID.String(), state))
}

func requireLockedOut(t *testing.T, done <-chan error, who string) {
	t.Helper()
	select {
	case err := <-done:
		require.Equal(t, ServerIsLocked, LobbyErrorCode(err), "%s: %v", who, err)
	case <-time.After(6 * time.Second):
		t.Fatalf("%s: the find was not refused", who)
	}
}

func (e *searchEnv) requireNoTicket(s *sessionWS, during time.Duration, who string) {
	e.t.Helper()
	for end := time.Now().Add(during); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		require.Empty(e.t, e.tickets(s), "%s is in the matchmaker", who)
	}
}

// A player whom a moderator has locked out stays out of public matchmaking whoever leads the party.
func TestModeratorLockout_PartyMemberStaysOut(t *testing.T) {
	t.Run("the member presses Find too", func(t *testing.T) {
		e := newFindEnv(t)
		leader, member := e.finder("leader"), e.finder("member")
		e.partyGroup("friends", leader, member)
		e.lockOut(member)

		search := e.find(leader, e.groupParams(leader, "friends"))
		time.Sleep(100 * time.Millisecond)
		requireLockedOut(t, e.find(member, e.groupParams(member, "friends")), "the locked out member's own find")
		e.requireNoTicket(member, 3*time.Second, "the locked out member")
		_ = search
	})

	t.Run("tablet party", func(t *testing.T) {
		e := newFindEnv(t)
		leader, member := e.finder("leader"), e.finder("member")
		for _, s := range []*sessionWS{leader, member} {
			params, _ := LoadParams(s.Context())
			params.loginPayload = &evr.LoginProfile{NevrSocial: 1}
		}
		e.env.tabletParty(27, leader, member)
		e.lockOut(member)

		search := e.find(leader, e.params(leader, 30*time.Second))
		e.requireNoTicket(member, 2*time.Second, "the locked out member")
		requireLockedOut(t, search, "the search of a party with a locked out member")
	})

	t.Run("the member joins the party while the leader searches", func(t *testing.T) {
		e := newFindEnv(t)
		leader, member := e.finder("leader"), e.finder("member")
		e.partyGroup("friends", leader)
		e.lockOut(member)

		p := e.groupParams(leader, "friends")
		p.CurrentMatchID = MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"} // no wait for followers, a pause of 3 s
		e.find(leader, p)
		require.Eventually(t, func() bool { return len(e.tickets(leader)) == 1 }, 8*time.Second, 5*time.Millisecond, "the leader has no ticket")
		_, _, err := JoinPartyGroup(member, "friends", MatchID{})
		require.NoError(t, err)
		e.requireNoTicket(member, 3*time.Second, "the locked out member")
	})

	// Control: the same party without a lockout is on one ticket.
	t.Run("no lockout", func(t *testing.T) {
		e := newFindEnv(t)
		leader, member := e.finder("leader"), e.finder("member")
		e.partyGroup("friends", leader, member)
		e.find(leader, e.groupParams(leader, "friends"))
		time.Sleep(100 * time.Millisecond)
		e.find(member, e.groupParams(member, "friends"))
		require.Eventually(t, func() bool { return e.sameTicket(leader, member) != "" }, 5*time.Second, 5*time.Millisecond, "the party has no ticket")
	})
}
