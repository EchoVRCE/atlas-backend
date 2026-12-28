package server

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

// searchingTracker says who searches: everybody but those in stopped.
type searchingTracker struct {
	testTracker
	stopped map[uuid.UUID]bool
}

func (s *searchingTracker) GetLocalBySessionIDStreamUserID(sessionID uuid.UUID, stream PresenceStream, _ uuid.UUID) *PresenceMeta {
	if stream.Mode != StreamModeMatchmaking || s.stopped[sessionID] {
		return nil
	}
	return &PresenceMeta{}
}

// matchmaker gives a builderWorld the real matchmaker and processor, whose matches go to the builder.
func (w *builderWorld) matchmaker() (*LocalMatchmaker, *searchingTracker) {
	w.t.Helper()
	mm, cleanup := createProcessorTestMatchmaker(w.t, zap.NewNop())
	w.t.Cleanup(cleanup)
	mm.router, mm.metrics = &testMessageRouter{}, &testMetrics{}
	mm.statsCompletions, mm.statsSnapshot = NewBuffer(10), atomic.NewPointer(&api.MatchmakerStats{})
	wireEvrProcessor(mm, NewRuntimeGoLogger(zap.NewNop()))
	mm.OnMatchedEntries(w.builder.handleMatchedEntries)
	before := globalMatchmaker.Load()
	globalMatchmaker.Store(mm)
	w.t.Cleanup(func() { globalMatchmaker.Store(before) })
	tracker := &searchingTracker{stopped: map[uuid.UUID]bool{}}
	w.builder.tracker = tracker
	return mm, tracker
}

// search is what the search of each of these players does on its fallback timer (lobbyMatchMakeWithFallback): the old ticket
// goes out and a new one goes in.
func (w *builderWorld) search(mm *LocalMatchmaker, players []*MatchmakerEntry) {
	w.t.Helper()
	for _, p := range players {
		mm.Remove([]string{p.Ticket})
		ticket, _, err := mm.Add(context.Background(), []*MatchmakerPresence{p.Presence}, p.Presence.SessionId, "", "*", 2, 100, 2, p.StringProperties, p.NumericProperties)
		require.NoError(w.t, err)
		p.Ticket = ticket
	}
}

// tickets is how many tickets each of these players has in the matchmaker.
func (w *builderWorld) tickets(mm *LocalMatchmaker, players []*MatchmakerEntry) []int {
	mm.Lock()
	defer mm.Unlock()
	out := make([]int, 0, len(players))
	for _, p := range players {
		out = append(out, len(mm.sessionTickets[p.Presence.SessionId]))
	}
	return out
}

// Eight players search, every game server is busy for a few rounds, then five become free: the eight get one of them.
func TestMatchWaiting_SamePlayersTakeOneServer(t *testing.T) {
	w := newBuilderWorld(t)
	mm, _ := w.matchmaker()
	guild := uuid.Must(uuid.NewV4())
	players := w.match(guild, evr.ModeArenaPublic, 8)

	for range 3 {
		w.search(mm, players)
		mm.Process()
	}
	w.search(mm, players)
	require.Empty(t, w.started())
	w.free(guild, 5)
	require.Eventually(t, func() bool { return len(w.started()) > 0 }, builderRetry, 20*time.Millisecond)
	time.Sleep(time.Second)

	// The next round, before the players' searches have ended.
	mm.Process()
	time.Sleep(time.Second)
	require.Len(t, w.started(), 1, "game servers used for the same eight players")
	w.seats.mu.Lock()
	defer w.seats.mu.Unlock()
	for _, p := range players {
		require.Len(t, w.seats.joined[p.Presence.SessionID], 1, "a player was given a seat in more than one match")
	}
}

// A match with players of another one that still waits for a game server is not started. The rest of its players go back to
// the queue; the others have their match coming.
func TestMatchWaiting_OthersGoBackToTheQueue(t *testing.T) {
	w := newBuilderWorld(t)
	mm, _ := w.matchmaker()
	guild := uuid.Must(uuid.NewV4())
	waiting, others := w.match(guild, evr.ModeArenaPublic, 8), w.match(guild, evr.ModeArenaPublic, 4)

	w.search(mm, waiting)
	mm.Process()
	time.Sleep(300 * time.Millisecond) // the builder has it, and finds no game server

	w.search(mm, waiting[:4])
	w.search(mm, others)
	mm.Process()
	require.Eventually(t, func() bool {
		in := w.tickets(mm, others)
		return in[0] == 1 && in[1] == 1 && in[2] == 1 && in[3] == 1
	}, 3*time.Second, 20*time.Millisecond, "the four who are in no other match are not back in the queue")
	require.Equal(t, []int{0, 0, 0, 0}, w.tickets(mm, waiting[:4]))

	w.free(guild, 2)
	require.Eventually(t, func() bool { return len(w.started()) == 1 }, builderRetry, 20*time.Millisecond)
	time.Sleep(time.Second)
	require.Len(t, w.started(), 1)
}

// The players of a match that could not be built go back into the matchmaker, but not a player whose search has added a newer
// ticket since, and not one who has stopped searching.
func TestMatchWaiting_NobodyIsPutBackTwice(t *testing.T) {
	w := newBuilderWorld(t)
	mm, tracker := w.matchmaker()
	guild := uuid.Must(uuid.NewV4())
	refused := w.match(guild, evr.ModeArenaPublic, 7) // an odd number of players
	players := make([]*MatchmakerEntry, len(refused))
	for i, p := range refused {
		later := *p
		players[i] = &later
	}
	w.search(mm, players[:3])
	tracker.stopped[players[3].Presence.SessionID] = true

	w.builder.handleMatchedEntries([][]*MatchmakerEntry{refused})
	require.Equal(t, []int{1, 1, 1, 0, 1, 1, 1}, w.tickets(mm, players))
}

// A match that could not be built puts the tickets of those who still search back into the matchmaker, and tells them by the guild's matchmaking stream. A search whose time has run out, and one the player has
// cancelled, must have left that stream by then: nobody is matched who has stopped searching.
func TestMatchWaiting_AnEndedSearchIsNotPutBack(t *testing.T) {
	e := newFindEnv(t)
	e.env.ep.config.GetMatchmaker().IntervalSec = 60 // no renewal: the ticket that comes back is the one that was taken
	before := globalMatchmaker.Load()
	globalMatchmaker.Store(e.env.mm)
	t.Cleanup(func() { globalMatchmaker.Store(before) })
	builder := NewLobbyBuilder(zap.NewNop(), &builderServers{}, e.env.sessions, e.registry, e.tracker, &testMetrics{})

	ranOut, cancelled, searching := e.finder("ran out"), e.finder("cancelled"), e.finder("searching")
	answer := e.find(ranOut, e.params(ranOut, 6*time.Second))
	e.find(cancelled, e.params(cancelled, time.Minute))
	e.find(searching, e.params(searching, time.Minute))

	// The matchmaker makes a match of the three: their tickets leave it, and the builder gets the entries.
	var match []*MatchmakerEntry
	matched := make(map[*sessionWS]string)
	for _, s := range []*sessionWS{ranOut, cancelled, searching} {
		require.Eventually(t, func() bool { return len(e.tickets(s)) == 1 }, 5*time.Second, 5*time.Millisecond, "%s has no ticket", s.Username())
		matched[s] = e.tickets(s)[0]
		e.env.mm.Lock()
		match = append(match, e.env.mm.indexes[matched[s]].Entries...)
		e.env.mm.Unlock()
		e.env.mm.Remove([]string{matched[s]})
	}
	require.Len(t, match, 3)

	requireTimeoutAnswer(t, answer, 15*time.Second, "the search that runs out")
	require.NoError(t, LeaveMatchmakingStream(e.logger, cancelled)) // what a cancel does (lobbyPendingSessionCancel)

	builder.handleMatchedEntries([][]*MatchmakerEntry{match}) // three players are no match: refused
	require.Equal(t, []string{matched[searching]}, e.tickets(searching), "the player who still searches is not put back")
	require.Empty(t, e.tickets(ranOut), "the search ran out, the player was told so, and their ticket is back in the matchmaker")
	require.Empty(t, e.tickets(cancelled), "the player cancelled, and their ticket is back in the matchmaker")
}
