package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Two ping checks of one player can run at the same moment (the party leader's join and the member's own).
// Neither may cut the other off: both would be refused because of a server that "could not be reached".

// slowPingSession answers every ping request after the time the ping takes, with a result for each server the
// request names, as a game does.
type slowPingSession struct {
	*pingTestSession
	takes time.Duration
	rtt   int // 0: the servers do not answer the game
}

func (s *slowPingSession) SendBytes(payload []byte, _ bool) error {
	msgs, err := evr.ParsePacket(payload)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		req, ok := m.(*evr.LobbyPingRequest)
		if !ok {
			continue
		}
		s.mu.Lock()
		s.sends++
		s.mu.Unlock()
		time.AfterFunc(s.takes, func() {
			for _, ep := range req.Endpoints {
				s.history.Add(ep.ExternalIP, s.rtt, 10, time.Now().Add(-time.Hour))
			}
			notifyPreJoinPingWaiter(s.id)
		})
	}
	return nil
}

// slowPingWorld is one online player who has measured no server yet.
func slowPingWorld(t *testing.T, takes time.Duration, rtt int) (w *pingTestWorld, s *slowPingSession, entrants []*EvrMatchPresence) {
	t.Helper()
	w = newPingTestWorld(t)
	sid := uuid.Must(uuid.NewV4())
	s = &slowPingSession{pingTestSession: w.addSession(sid, 0), takes: takes, rtt: rtt}
	w.registry.sessions[sid] = s
	return w, s, []*EvrMatchPresence{{SessionID: sid, UserID: uuid.Must(uuid.NewV4()), Username: "member"}}
}

// startPingCheck starts one join's ping check of the entrants; its verdict comes on the channel.
func (w *pingTestWorld) startPingCheck(label *MatchLabel, entrants []*EvrMatchPresence) <-chan error {
	verdict := make(chan error, 1)
	go func() { verdict <- w.pipeline.validatePreJoinPing(context.Background(), zap.NewNop(), label, entrants) }()
	return verdict
}

func TestPreJoinPing_TwoChecksOfOnePlayerBothPass(t *testing.T) {
	for _, gap := range []time.Duration{10 * time.Millisecond, 40 * time.Millisecond, 70 * time.Millisecond} {
		t.Run("the second "+gap.String()+" after the first", func(t *testing.T) {
			w, _, entrants := slowPingWorld(t, 80*time.Millisecond, 80)
			first := w.startPingCheck(w.label, entrants)
			time.Sleep(gap)
			second := w.startPingCheck(w.label, entrants)
			require.NoError(t, <-first, "the first check must not be cut off by the second")
			require.NoError(t, <-second, "the second check must get its answer")
		})
	}
}

// Two checks for two servers: the answer to the first request says nothing about the second server, so the
// second check goes on waiting for its own.
func TestPreJoinPing_TwoChecksForTwoServersBothPass(t *testing.T) {
	w, s, entrants := slowPingWorld(t, 80*time.Millisecond, 80)
	other := &MatchLabel{
		ID:      MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
		Mode:    evr.ModeSocialPublic,
		GroupID: w.label.GroupID,
		GameServer: &GameServerPresence{SessionID: uuid.Must(uuid.NewV4()), Endpoint: evr.Endpoint{
			InternalIP: net.ParseIP("10.0.0.6"), ExternalIP: net.ParseIP("203.0.113.8"), Port: 6792}},
	}
	// An old measurement of the second server is no answer to the ping either.
	s.history.GameServerLatencies["203.0.113.8"] = []LatencyHistoryItem{{Timestamp: time.Now().Add(-30 * time.Minute), RTT: 900 * time.Millisecond}}

	first := w.startPingCheck(w.label, entrants)
	time.Sleep(40 * time.Millisecond)
	second := w.startPingCheck(other, entrants)
	require.NoError(t, <-first)
	require.NoError(t, <-second, "the other check's answer must not end this one")
	require.Equal(t, 2, s.sendCount(), "each check asked once")
}

// The check still refuses: a server the game gets no ping from is refused in both checks, as soon as the
// game has answered (not at the 5 second timeout), and no waiter is left behind.
func TestPreJoinPing_AnUnreachableServerIsStillRefused(t *testing.T) {
	w, s, entrants := slowPingWorld(t, 80*time.Millisecond, 0)
	start := time.Now()
	first := w.startPingCheck(w.label, entrants)
	time.Sleep(40 * time.Millisecond)
	second := w.startPingCheck(w.label, entrants)
	require.ErrorIs(t, <-first, ErrPreJoinPingFailed)
	require.ErrorIs(t, <-second, ErrPreJoinPingFailed)
	require.Less(t, time.Since(start), preJoinPingTimeout/2)
	require.False(t, notifyPreJoinPingWaiter(s.id), "no waiter is left behind")
}

// Of two checks of a player who never answers, the first one's end must not take the second one's place in
// the queue: the late answer still reaches the second.
func TestPreJoinPing_TheFirstChecksTimeoutLeavesTheSecondWaiting(t *testing.T) {
	w, s, entrants := slowPingWorld(t, time.Hour, 80) // the answer is given by hand below
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- w.pipeline.validatePreJoinPing(ctx, zap.NewNop(), w.label, entrants) }()
	require.Eventually(t, func() bool { return s.sendCount() == 1 }, time.Second, time.Millisecond)
	second := w.startPingCheck(w.label, entrants)
	require.Eventually(t, func() bool { return s.sendCount() == 2 }, time.Second, time.Millisecond)

	cancel()
	require.ErrorIs(t, <-first, ErrPreJoinPingFailed)

	s.history.Add(w.endpoint.ExternalIP, 80, 10, time.Now().Add(-time.Hour))
	require.True(t, notifyPreJoinPingWaiter(s.id), "the second check is still waiting")
	require.NoError(t, <-second)
}
