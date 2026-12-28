package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// soloSearch starts a player's search as lobbyFind does once the player is let in: on the guild's
// matchmaking stream, then the ticket loop. leave takes the player out of the search as a join or a
// cancel does.
func (e *searchEnv) soloSearch(s *sessionWS) (leave func()) {
	e.t.Helper()
	p := e.params(s, time.Minute)
	ctx, cancel := context.WithCancel(s.Context())
	require.NoError(e.t, JoinMatchmakingStream(e.logger, s, p))
	done := make(chan struct{})
	e.t.Cleanup(func() { cancel(); <-done }) // before the matchmaker is closed
	go func() {
		defer close(done)
		_ = e.env.ep.lobbyMatchMakeWithFallback(ctx, e.logger, s, p, nil)
	}()
	return func() {
		_ = LeaveMatchmakingStream(e.logger, s)
		cancel()
		<-done
	}
}

// Ten players press Find at once where four tickets are allowed. The matchmaker makes a match of two
// whenever it holds two tickets. Everybody must get a match: the limit bounds how many tickets the
// matchmaker holds, and must not stop the queue.
func TestTicketLimit_QueueGoesOnWithMorePlayersThanTheLimit(t *testing.T) {
	const limit, players = 4, 10
	e := newSearchEnv(t, limit)

	sessions := make([]*sessionWS, players)
	for i := range sessions {
		sessions[i] = e.player(fmt.Sprintf("player%d", i))
		// Everybody is on the stream before the first ticket is asked for, as when they press Find together.
		require.NoError(t, JoinMatchmakingStream(e.logger, sessions[i], e.params(sessions[i], time.Minute)))
	}
	searching := make(map[*sessionWS]func(), players)
	for _, s := range sessions {
		searching[s] = e.soloSearch(s)
	}

	tickets := func() int {
		var ids []string
		for _, s := range sessions {
			ids = append(ids, s.id.String())
		}
		return len(e.env.mm.TicketsForPartyOrSessions("", ids))
	}
	time.Sleep(500 * time.Millisecond) // everybody has asked for a ticket once, nobody a second time
	require.LessOrEqual(t, tickets(), limit, "live tickets, all players asking at once")

	deadline := time.Now().Add(12 * time.Second)
	for len(searching) > 0 && time.Now().Before(deadline) {
		require.LessOrEqual(t, tickets(), limit, "live tickets")
		var pair []*sessionWS
		for s := range searching {
			if len(e.tickets(s)) > 0 && len(pair) < 2 {
				pair = append(pair, s)
			}
		}
		if len(pair) == 2 {
			for _, s := range pair {
				e.env.mm.Remove(e.tickets(s))
				searching[s]()
				delete(searching, s)
			}
			continue
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(searching); n != 0 {
		t.Fatalf("%d of %d players never got into the matchmaker in 12 renewals with a limit of %d tickets: the queue has stopped", n, players, limit)
	}
}

// Two players hold the two tickets allowed when a third presses Find. The two keep their tickets through
// every renewal, the third waits, and when one of the two is matched the third takes the free place.
func TestTicketLimit_TicketHoldersKeepTheirPlaceAtTheLimit(t *testing.T) {
	e := newSearchEnv(t, 2)
	first, second, third := e.player("first"), e.player("second"), e.player("third")

	leaveFirst := e.soloSearch(first)
	e.soloSearch(second)
	hold := func(s *sessionWS, within time.Duration) bool {
		for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if len(e.tickets(s)) == 1 {
				return true
			}
		}
		return false
	}
	require.True(t, hold(first, 10*time.Second) && hold(second, 10*time.Second), "the first two players have no ticket")

	e.soloSearch(third)
	for end := time.Now().Add(3500 * time.Millisecond); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		require.Empty(t, e.tickets(third), "the third player got a ticket over the limit")
	}
	require.True(t, hold(first, 10*time.Second), "the first player lost their ticket to the limit at a renewal")
	require.True(t, hold(second, 10*time.Second), "the second player lost their ticket to the limit at a renewal")

	e.env.mm.Remove(e.tickets(first))
	leaveFirst()
	require.True(t, hold(third, 15*time.Second), "a place is free and the waiting player does not get it")
}

// A ticket that is being renewed holds one place, whether the matchmaker has it at that moment or not, and so does a party's,
// whose members are on the stream too. With two places, the second stays free through the whole renewal, and a third ticket is
// refused.
func TestTicketLimit_ATicketBeingRenewedCountsOnce(t *testing.T) {
	for _, party := range []bool{false, true} {
		t.Run(fmt.Sprintf("party=%t", party), func(t *testing.T) {
			e := newSearchEnv(t, 2)
			onStream := func(name string) (*sessionWS, *LobbySessionParameters) {
				s := e.player(name)
				p := e.params(s, time.Minute)
				require.NoError(t, JoinMatchmakingStream(e.logger, s, p))
				return s, p
			}
			renewing, renewingParams := onStream("renewing")
			second, secondParams := onStream("second")
			third, thirdParams := onStream("third")
			var group *LobbyGroup
			if party {
				member, _ := onStream("member")
				e.partyGroup("friends", renewing, member)
				var err error
				group, _, err = JoinPartyGroup(renewing, "friends", MatchID{})
				require.NoError(t, err)
				require.Equal(t, 2, group.Size())
			}
			ep := e.env.ep
			add := func() string {
				ticket, err := ep.addTicket(context.Background(), e.logger, renewing, renewingParams, group, DefaultMatchmakerTicketConfigs[renewingParams.Mode])
				require.NoError(t, err)
				require.Equal(t, []string{ticket}, e.tickets(renewing))
				return ticket
			}
			requireOneFreePlace := func(when string) {
				t.Helper()
				release, ok := ep.takeTicketPlace(e.logger, second, secondParams, nil, false)
				require.True(t, ok, "%s: one of the two places is free, and the player who asks for it is refused", when)
				_, ok = ep.takeTicketPlace(e.logger, third, thirdParams, nil, false)
				require.False(t, ok, "%s: a third ticket was let in where two are allowed", when)
				release()
			}

			ticket := add()
			requireOneFreePlace("before the renewal")
			release, ok := ep.takeTicketPlace(e.logger, renewing, renewingParams, group, true)
			require.True(t, ok)
			requireOneFreePlace("the old ticket is still in")
			e.env.mm.Remove([]string{ticket})
			requireOneFreePlace("the old ticket is out and the new one not yet in")
			add()
			requireOneFreePlace("the new ticket is in")
			release()
			requireOneFreePlace("after the renewal")
		})
	}
}
