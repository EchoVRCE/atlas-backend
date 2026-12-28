package server

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/atomic"
)

// searchTracker is the party fixtures' tracker with the stream reads and the untrack that a search uses
// answered from what was tracked.
type searchTracker struct {
	*partyStreamTracker
}

func (t *searchTracker) CountByStream(stream PresenceStream) int {
	return len(t.ListByStream(stream, true, true))
}

func (t *searchTracker) ListLocalSessionIDByStream(stream PresenceStream) []uuid.UUID {
	var ids []uuid.UUID
	for _, p := range t.ListByStream(stream, true, true) {
		ids = append(ids, p.ID.SessionID)
	}
	return ids
}

func (t *searchTracker) Untrack(sessionID uuid.UUID, stream PresenceStream, userID uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.presences, presenceKey{sessionID: sessionID, stream: stream, userID: userID})
}

// searchEnv is one guild whose players search: the party fixture's pipeline (real party registry, real
// matchmaker, which the test works by hand) with the matchmaker's interval at one second, its shortest,
// so that a search renews its ticket every second.
type searchEnv struct {
	*partyCapFixture
	tracker *searchTracker
}

func newSearchEnv(t *testing.T, maxTickets int) *searchEnv {
	t.Helper()
	f := newPartyCapFixture(t)
	noPing := false
	ServiceSettingsUpdate(&ServiceSettingsData{
		Matchmaking: GlobalMatchmakingSettings{RequirePreMatchPing: &noPing, MaxMatchmakingTickets: maxTickets},
	})
	config := NewConfig(loggerForTest(t))
	config.Matchmaker.IntervalSec = 1
	config.Matchmaker.MaxIntervals = 2
	tracker := &searchTracker{partyStreamTracker: f.env.tracker}
	f.env.ep.config = config
	f.env.ep.logger = loggerForTest(t)
	f.env.ep.nk.tracker = tracker
	return &searchEnv{partyCapFixture: f, tracker: tracker}
}

// player is one client's session, able to search.
func (e *searchEnv) player(name string) *sessionWS {
	e.t.Helper()
	s := e.session(name, false)
	s.matchmaker = e.env.mm
	s.tracker = e.tracker
	s.pipeline.tracker = e.tracker
	s.pipeline.router = &DummyMessageRouter{}
	s.outgoingCh = make(chan []byte, 256)
	return s
}

func (e *searchEnv) params(s *sessionWS, timeout time.Duration) *LobbySessionParameters {
	p := makeMatchmakeTestLobbyParams(s.userID, e.groupID, evr.ModeArenaPublic, 1)
	p.MatchmakingTimeout = timeout
	return p
}

// tickets are the live tickets that carry the session.
func (e *searchEnv) tickets(s *sessionWS) []string {
	return e.env.mm.TicketsForPartyOrSessions("", []string{s.id.String()})
}

func (e *searchEnv) onSearchStream(s *sessionWS, p *LobbySessionParameters) bool {
	return e.tracker.GetLocalBySessionIDStreamUserID(s.id, p.MatchmakingStream(), s.userID) != nil
}

// newFindEnv is a searchEnv on the test database, on which a whole find runs (lobbyAuthorize reads and
// writes storage).
func newFindEnv(t *testing.T) *searchEnv {
	t.Helper()
	db := NewDB(t)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(3) // the package's other tests keep most of the server's connections open
	e := newSearchEnv(t, 0)
	e.env.ep.db = db
	e.env.ep.nk.db = db
	e.env.ep.nk.storageIndex = unindexedStorage{}
	e.env.ep.nk.leaderboardCache = NewLocalLeaderboardCache(context.Background(), loggerForTest(t), loggerForTest(t), db)
	return e
}

// finder is a player with an account in the database.
func (e *searchEnv) finder(name string) *sessionWS {
	e.t.Helper()
	s := e.player(name)
	params, _ := LoadParams(s.Context())
	params.profile.account.User.Id = s.userID.String()
	params.loginSession = s
	params.latencyHistory = atomic.NewPointer(NewLatencyHistory())
	InsertUser(e.t, e.env.ep.db, s.userID)
	return s
}

// find runs one find request to its end, as lobbySessionRequest does. An error that comes back is what
// the client is told (answerLobbySessionRequestError); nil is no answer at all.
func (e *searchEnv) find(s *sessionWS, p *LobbySessionParameters) <-chan error {
	ctx, cancel := context.WithCancel(s.Context())
	done, ended := make(chan error, 1), make(chan struct{})
	e.t.Cleanup(func() { cancel(); <-ended }) // before the matchmaker is closed
	go func() {
		defer close(ended)
		defer cancel()
		done <- e.env.ep.handleLobbySessionRequest(ctx, e.logger, s, &evr.LobbyFindSessionRequest{}, p)
	}()
	return done
}
