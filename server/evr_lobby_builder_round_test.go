package server

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// builderWorld is a lobby builder between players who search and the game servers of their guilds. The builder and the join
// of a player are the real ones; the game servers are a list, and every seat asked for is granted.
type builderWorld struct {
	t       *testing.T
	builder *LobbyBuilder
	servers *builderServers
	seats   *builderSeats
	players *sessionMapRegistry
	host    *sessionWS
}

// builderServers is the part of the service the builder finds and prepares a game server through.
type builderServers struct {
	runtime.NakamaModule
	mu      sync.Mutex
	free    map[string]*MatchLabel // the servers that wait for a match, by the ID of the match they wait in
	started []MatchSettings        // the matches that got a server, in order
}

func (s *builderServers) MatchList(_ context.Context, _ int, _ bool, _ string, _, _ *int, query string) ([]*api.Match, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	matches := make([]*api.Match, 0, len(s.free))
	for id, label := range s.free {
		if strings.Contains(query, regexEscapeForBluge(label.GameServer.GroupIDs[0].String())) {
			matches = append(matches, &api.Match{MatchId: id, Label: wrapperspb.String(label.GetLabel())})
		}
	}
	return matches, nil
}

func (s *builderServers) MatchSignal(_ context.Context, id string, data string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	label, ok := s.free[id]
	if !ok {
		return SignalResponse{Message: "session already prepared"}.String(), nil
	}
	delete(s.free, id)
	signal, settings := SignalEnvelope{}, MatchSettings{}
	if err := json.Unmarshal([]byte(data), &signal); err != nil {
		return "", err
	}
	if err := json.Unmarshal(signal.Payload, &settings); err != nil {
		return "", err
	}
	s.started = append(s.started, settings)
	label.LobbyType, label.Mode, label.GroupID = PublicLobby, settings.Mode, &settings.GroupID
	return SignalResponse{Success: true, Payload: label.GetLabel()}.String(), nil
}

func (s *builderServers) StorageRead(context.Context, []*runtime.StorageRead) ([]*api.StorageObject, error) {
	return nil, nil
}

// builderSeats grants every seat and keeps who got one where.
type builderSeats struct {
	MatchRegistry
	mu     sync.Mutex
	joined map[uuid.UUID][]uuid.UUID // the matches a session got a seat in
}

func (r *builderSeats) JoinAttempt(_ context.Context, id uuid.UUID, node string, userID, sessionID uuid.UUID, username string, _ int64, _ map[string]string, _, _, _ string, _ map[string]string) (bool, bool, bool, string, string, []*MatchPresence) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.joined[sessionID] = append(r.joined[sessionID], id)
	presence, _ := json.Marshal(&EvrMatchPresence{Node: node, UserID: userID, SessionID: sessionID, Username: username, EntrantID: NewEntrantID()})
	return true, true, true, string(presence), "{}", nil
}

func newBuilderWorld(t *testing.T) *builderWorld {
	t.Helper()
	original := ServiceSettings()
	ServiceSettingsUpdate(&ServiceSettingsData{})
	t.Cleanup(func() { ServiceSettingsUpdate(original) })
	w := &builderWorld{
		t:       t,
		servers: &builderServers{free: map[string]*MatchLabel{}},
		seats:   &builderSeats{joined: map[uuid.UUID][]uuid.UUID{}},
		players: &sessionMapRegistry{sessions: map[uuid.UUID]Session{}},
		host:    capturingSession(t, &testTracker{}),
	}
	w.host.outgoingCh = make(chan []byte, 4096)
	w.players.sessions[w.host.id] = w.host
	w.builder = NewLobbyBuilder(zap.NewNop(), w.servers, w.players, w.seats, &testTracker{}, &testMetrics{})
	return w
}

// free gives a guild n game servers that wait for a match.
func (w *builderWorld) free(guild uuid.UUID, n int) {
	w.servers.mu.Lock()
	defer w.servers.mu.Unlock()
	for range n {
		label := &MatchLabel{
			ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
			LobbyType: UnassignedLobby,
			Mode:      evr.ModeUnloaded,
			GameServer: &GameServerPresence{
				SessionID: w.host.id,
				GroupIDs:  []uuid.UUID{guild},
				Endpoint:  evr.Endpoint{InternalIP: net.IPv4(10, 0, 0, 1), ExternalIP: net.IPv4(198, 51, 100, byte(len(w.servers.free)+1)), Port: 6792},
			},
		}
		w.servers.free[label.ID.String()] = label
	}
}

// started is "guild mode" of each match that got a game server, in order.
func (w *builderWorld) started() []string {
	w.servers.mu.Lock()
	defer w.servers.mu.Unlock()
	out := make([]string, 0, len(w.servers.started))
	for _, s := range w.servers.started {
		out = append(out, s.GroupID.String()+" "+s.Mode.String())
	}
	return out
}

// match is a made match of n players who search in this guild and mode, each with a ticket of their own.
func (w *builderWorld) match(guild uuid.UUID, mode evr.Symbol, n int) []*MatchmakerEntry {
	w.t.Helper()
	entrants := make([]*MatchmakerEntry, 0, n)
	for range n {
		s := capturingSession(w.t, &testTracker{})
		s.username = atomic.NewString("player")
		s.ctx = context.WithValue(s.ctx, ctxSessionParametersKey{}, atomic.NewPointer(&SessionParameters{loginSession: s, profile: &EVRProfile{}}))
		w.players.sessions[s.id] = s
		strs := map[string]string{"group_id": guild.String(), "game_mode": mode.String()}
		nums := map[string]float64{"max_count": 8, "count_multiple": 2, "max_rtt": 250, "rtt_test": 40, "rating_mu": 25, "rating_sigma": 8.33, "timestamp": float64(time.Now().Unix())}
		props := map[string]any{}
		for k, v := range strs {
			props[k] = v
		}
		for k, v := range nums {
			props[k] = v
		}
		entrants = append(entrants, &MatchmakerEntry{
			Ticket:            "ticket-" + s.id.String(),
			Presence:          &MatchmakerPresence{UserId: s.userID.String(), SessionId: s.id.String(), Username: "player", Node: "testnode", SessionID: s.id},
			Properties:        props,
			StringProperties:  strs,
			NumericProperties: nums,
		})
	}
	return entrants
}

const builderRetry = (ServerAllocationRetrySeconds + 3) * time.Second

// A match for which no game server is free waits for one. The other match of the round has a server and starts at once.
func TestMatchBuilding_MatchWithoutServerHoldsUpNoOther(t *testing.T) {
	w := newBuilderWorld(t)
	busy, idle := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	w.free(idle, 1)

	go w.builder.handleMatchedEntries([][]*MatchmakerEntry{w.match(busy, evr.ModeArenaPublic, 8), w.match(idle, evr.ModeArenaPublic, 8)})
	want := []string{idle.String() + " echo_arena"}
	require.Eventually(t, func() bool { return slices.Equal(want, w.started()) }, 3*time.Second, 20*time.Millisecond,
		"the match that has a game server waits for the one that has none")

	// The first match has not been given up: the next free server is its own.
	w.free(busy, 1)
	want = append(want, busy.String()+" echo_arena")
	require.Eventually(t, func() bool { return slices.Equal(want, w.started()) }, builderRetry, 20*time.Millisecond)
}

// A match that cannot be built (here an odd number of players) takes no other match of the round with it.
func TestMatchBuilding_RefusedMatchDropsNoOther(t *testing.T) {
	w := newBuilderWorld(t)
	guild := uuid.Must(uuid.NewV4())
	w.free(guild, 2)

	go w.builder.handleMatchedEntries([][]*MatchmakerEntry{w.match(guild, evr.ModeArenaPublic, 7), w.match(guild, evr.ModeArenaPublic, 8), w.match(guild, evr.ModeCombatPublic, 8)})
	require.Eventually(t, func() bool {
		return slices.Equal([]string{guild.String() + " echo_arena", guild.String() + " echo_combat"}, w.started())
	}, 3*time.Second, 20*time.Millisecond, "the matches after the refused one were not started")
}

// The order of the round is kept: with one free server the first match gets it, and the second gets the next one.
func TestMatchBuilding_FirstMatchOfTheRoundHasTheFirstServer(t *testing.T) {
	w := newBuilderWorld(t)
	guild := uuid.Must(uuid.NewV4())
	w.free(guild, 1)

	go w.builder.handleMatchedEntries([][]*MatchmakerEntry{w.match(guild, evr.ModeCombatPublic, 8), w.match(guild, evr.ModeArenaPublic, 8)})
	want := []string{guild.String() + " echo_combat"}
	require.Eventually(t, func() bool { return slices.Equal(want, w.started()) }, 3*time.Second, 20*time.Millisecond)
	w.free(guild, 1)
	want = append(want, guild.String()+" echo_arena")
	require.Eventually(t, func() bool { return slices.Equal(want, w.started()) }, builderRetry, 20*time.Millisecond)
}
