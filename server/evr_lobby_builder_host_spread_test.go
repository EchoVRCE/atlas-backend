package server

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// spreadServer is one game server in the list a pick reads.
type spreadServer struct {
	internalIP, externalIP string
	active                 bool          // it runs a match
	waited                 time.Duration // since its match was created; 0 = the label has no time
}

// pickServer lists the servers in the order given and returns the index of the one an allocation takes.
func pickServer(t *testing.T, rtts map[string]int, servers ...spreadServer) int {
	t.Helper()
	nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
	now := time.Now().UTC()
	for _, s := range servers {
		label := &MatchLabel{
			ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
			LobbyType: UnassignedLobby,
			Mode:      evr.ModeUnloaded,
			GameServer: &GameServerPresence{
				Endpoint: evr.Endpoint{InternalIP: net.ParseIP(s.internalIP), ExternalIP: net.ParseIP(s.externalIP), Port: 6792},
			},
		}
		if s.active {
			label.LobbyType, label.Mode = PublicLobby, evr.ModeArenaPublic
		}
		if s.waited > 0 {
			label.CreatedAt = now.Add(-s.waited)
		}
		id := label.ID.String()
		nk.matches = append(nk.matches, &api.Match{MatchId: id, Label: wrapperspb.String(label.GetLabel())})
		nk.labels[id] = label.GetLabel()
	}

	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))
	settings := &MatchSettings{Mode: evr.ModeArenaPublic, Level: evr.LevelArena}
	label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, rtts, settings, nil, false, false, "", nil)
	require.NoError(t, err)
	for i, m := range nk.matches {
		if m.MatchId == label.ID.String() {
			return i
		}
	}
	t.Fatalf("the allocated match %s is not in the list", label.ID)
	return -1
}

func TestLobbyGameServerAllocate_CountsMatchesPerPublicAddress(t *testing.T) {
	const siteA, siteB = "198.51.100.1", "198.51.100.2"

	t.Run("servers with their own internal address share the count of their public address", func(t *testing.T) {
		got := pickServer(t, map[string]int{siteA: 40, siteB: 40},
			spreadServer{internalIP: "10.0.0.2", externalIP: siteA, waited: 3 * time.Hour},
			spreadServer{internalIP: "10.0.0.3", externalIP: siteB, waited: time.Hour},
			spreadServer{internalIP: "10.0.0.1", externalIP: siteA, waited: time.Minute, active: true},
		)
		require.Equal(t, 1, got, "the server on the address without a match")
	})

	t.Run("the address with fewer matches goes first when all have some", func(t *testing.T) {
		got := pickServer(t, map[string]int{siteA: 40, siteB: 40},
			spreadServer{internalIP: "10.0.0.3", externalIP: siteA, waited: 3 * time.Hour},
			spreadServer{internalIP: "192.168.1.5", externalIP: siteB, waited: time.Hour},
			spreadServer{internalIP: "10.0.0.1", externalIP: siteA, waited: time.Minute, active: true},
			spreadServer{internalIP: "10.0.0.2", externalIP: siteA, waited: time.Minute, active: true},
			spreadServer{internalIP: "192.168.1.5", externalIP: siteB, waited: time.Minute, active: true},
		)
		require.Equal(t, 1, got, "the server on the address with one match, not two")
	})

	t.Run("a busy address still wins when its ping is more than 50 ms better", func(t *testing.T) {
		got := pickServer(t, map[string]int{siteA: 20, siteB: 90},
			spreadServer{internalIP: "10.0.0.3", externalIP: siteB, waited: 3 * time.Hour},
			spreadServer{internalIP: "10.0.0.2", externalIP: siteA, waited: time.Hour},
			spreadServer{internalIP: "10.0.0.1", externalIP: siteA, waited: time.Minute, active: true},
		)
		require.Equal(t, 1, got, "the server with the better ping")
	})
}

func TestLobbyGameServerAllocate_LongestWaitingServerFirst(t *testing.T) {
	const siteA, siteB, siteC = "198.51.100.1", "198.51.100.2", "198.51.100.3"
	rtts := map[string]int{siteA: 40, siteB: 40, siteC: 40}

	t.Run("the list has the newest first", func(t *testing.T) {
		got := pickServer(t, rtts,
			spreadServer{externalIP: siteA, waited: time.Minute},
			spreadServer{externalIP: siteB, waited: time.Hour},
			spreadServer{externalIP: siteC, waited: 2 * time.Hour},
		)
		require.Equal(t, 2, got)
	})

	t.Run("a server without a time goes last", func(t *testing.T) {
		got := pickServer(t, rtts,
			spreadServer{externalIP: siteA},
			spreadServer{externalIP: siteB, waited: time.Minute},
			spreadServer{externalIP: siteC},
		)
		require.Equal(t, 1, got)
	})
}

// Each rule above the count of active matches decides before the count and the waiting time do.
func TestSortLabelIndexes_HigherRulesBeforeCountAndWaitingTime(t *testing.T) {
	now := time.Now().UTC()
	fresh, waiting := &MatchLabel{CreatedAt: now}, &MatchLabel{CreatedAt: now.Add(-time.Hour)}

	cases := []struct {
		name          string
		better, worse labelIndex
	}{
		{"reachable", labelIndex{IsReachable: true}, labelIndex{}},
		{"region", labelIndex{IsRegionMatch: true}, labelIndex{}},
		{"not over 100 ms", labelIndex{}, labelIndex{IsHighLatency: true}},
		{"rating", labelIndex{Rating: 1}, labelIndex{}},
		{"priority for the mode", labelIndex{IsPriorityForMode: true}, labelIndex{}},
		{"ping gap over 50 ms", labelIndex{RTT: 20}, labelIndex{RTT: 80}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.better.Label, tc.better.ActiveCount = fresh, 9
			tc.worse.Label, tc.worse.ActiveCount = waiting, 0
			labels := []labelIndex{tc.worse, tc.better}
			sortLabelIndexes(labels)
			require.Same(t, fresh, labels[0].Label)
		})
	}

	t.Run("the count decides before the waiting time", func(t *testing.T) {
		labels := []labelIndex{{Label: waiting, ActiveCount: 1}, {Label: fresh}}
		sortLabelIndexes(labels)
		require.Same(t, fresh, labels[0].Label)
	})
}

func TestSortLabelIndexes_WaitingTime(t *testing.T) {
	now := time.Now().UTC()
	oldest, middle, newest := &MatchLabel{CreatedAt: now.Add(-2 * time.Hour)}, &MatchLabel{CreatedAt: now.Add(-time.Hour)}, &MatchLabel{CreatedAt: now}
	noTime := &MatchLabel{}

	labels := []labelIndex{{Label: nil}, {Label: newest}, {Label: noTime}, {Label: oldest}, {Label: middle}}
	sortLabelIndexes(labels)

	for i, want := range []*MatchLabel{oldest, middle, newest, nil, noTime} {
		require.True(t, want == labels[i].Label, "place %d", i)
	}
}

// registryNK lists the matches of a real match registry, in the order its search gives them.
type registryNK struct {
	*prepareFailNK
	registry *LocalMatchRegistry
}

func (n *registryNK) MatchList(ctx context.Context, limit int, _ bool, _ string, _, _ *int, query string) ([]*api.Match, error) {
	matches, _, err := n.registry.ListMatches(ctx, limit, wrapperspb.Bool(true), nil, nil, nil, wrapperspb.String(query), nil)
	return matches, err
}

func TestLobbyGameServerAllocate_RequestedGuildsAndRegionsBeforeWaitingTime(t *testing.T) {
	guildA, guildB, guildC := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	type server struct {
		regions []string
		guilds  []uuid.UUID
		waited  time.Duration
	}
	oneGuild, regional, pool := []uuid.UUID{guildA}, []string{"us-tx"}, []string{"us-tx", RegionDefault}

	cases := []struct {
		name    string
		guilds  []uuid.UUID
		regions []string
		servers []server
		want    int
	}{
		{"default requested, the default server is newer", oneGuild, []string{RegionDefault},
			[]server{{regional, oneGuild, time.Hour}, {pool, oneGuild, time.Minute}}, 1},
		{"default requested, the default server is older", oneGuild, []string{RegionDefault},
			[]server{{regional, oneGuild, time.Minute}, {pool, oneGuild, time.Hour}}, 1},
		{"in more of the requested guilds, and newer", []uuid.UUID{guildA, guildB, guildC}, nil,
			[]server{{pool, oneGuild, 3 * time.Hour}, {pool, []uuid.UUID{guildA, guildB}, 2 * time.Hour}, {pool, []uuid.UUID{guildC, guildA, guildB}, time.Minute}}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat)
			registry, _, err := createTestMatchRegistry(t, logger)
			require.NoError(t, err)
			nk := &registryNK{&prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}, registry}

			now := time.Now().UTC()
			ids := make([]string, 0, len(tc.servers))
			for i, s := range tc.servers {
				label := &MatchLabel{
					ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "node"},
					LobbyType: UnassignedLobby,
					CreatedAt: now.Add(-s.waited),
					GameServer: &GameServerPresence{
						Endpoint:    evr.Endpoint{ExternalIP: net.IPv4(198, 51, 100, byte(i+1)), Port: 6792},
						RegionCodes: s.regions,
						GroupIDs:    s.guilds,
					},
				}
				id := label.ID.String()
				ids = append(ids, id)
				nk.labels[id] = label.GetLabel()
				registry.matches.Store(label.ID.UUID, &MatchHandler{IDStr: id, PresenceList: NewMatchPresenceList()})
				require.NoError(t, registry.UpdateMatchLabel(label.ID.UUID, 10, "", label.GetLabel(), label.CreatedAt.Unix()))
			}
			registry.FlushPendingLabelUpdates()

			guilds := make([]string, 0, len(tc.guilds))
			for _, g := range tc.guilds {
				guilds = append(guilds, g.String())
			}
			settings := &MatchSettings{Mode: evr.ModeArenaPrivate, Level: evr.LevelArena}
			label, err := LobbyGameServerAllocate(context.Background(), NewRuntimeGoLogger(logger), nk, guilds, nil, settings, tc.regions, false, false, "", nil)
			require.NoError(t, err)
			require.Equal(t, ids[tc.want], label.ID.String())
		})
	}
}

func TestSortLabelIndexes_PreferenceBetweenCountAndWaitingTime(t *testing.T) {
	now := time.Now().UTC()
	fresh, waiting := &MatchLabel{CreatedAt: now}, &MatchLabel{CreatedAt: now.Add(-time.Hour)}

	labels := []labelIndex{{Label: waiting}, {Label: fresh, Preference: 1}}
	sortLabelIndexes(labels)
	require.Same(t, fresh, labels[0].Label, "the preference before the waiting time")

	labels = []labelIndex{{Label: waiting, Preference: 1, ActiveCount: 1}, {Label: fresh}}
	sortLabelIndexes(labels)
	require.Same(t, fresh, labels[0].Label, "the count before the preference")
}

func TestLobbyGameServerAllocate_ServerThatRefusedGoesBehindItsEquals(t *testing.T) {
	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))
	settings := &MatchSettings{Mode: evr.ModeArenaPublic, Level: evr.LevelArena}
	guild := []string{uuid.Must(uuid.NewV4()).String()}
	nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}

	now := time.Now().UTC()
	labels := make([]*MatchLabel, 0, 3)
	for i, waited := range []time.Duration{3 * time.Hour, 2 * time.Hour, time.Hour} {
		labels = append(labels, &MatchLabel{
			ID:         MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
			LobbyType:  UnassignedLobby,
			CreatedAt:  now.Add(-waited),
			GameServer: &GameServerPresence{Endpoint: evr.Endpoint{ExternalIP: net.IPv4(198, 51, 100, byte(i+1)), Port: 6792}},
		})
	}
	first, second, third := labels[0], labels[1], labels[2]
	// allocate returns the servers an allocation tries, in order: the last one takes the match.
	allocate := func() []string {
		nk.matches, nk.signaled = nil, nil
		for _, l := range labels {
			id := l.ID.String()
			nk.labels[id] = l.GetLabel()
			nk.matches = append(nk.matches, &api.Match{MatchId: id, Label: wrapperspb.String(l.GetLabel())})
		}
		_, err := LobbyGameServerAllocate(context.Background(), logger, nk, guild, nil, settings, nil, false, false, "", nil)
		require.NoError(t, err)
		return nk.signaled
	}

	nk.failures[first.ID.String()] = "refused"
	require.Equal(t, []string{first.ID.String(), second.ID.String()}, allocate(), "the longest waiting one refuses, the next takes the match")
	second.CreatedAt = now.Add(time.Hour) // it played, and waits again

	require.Equal(t, []string{third.ID.String()}, allocate(), "the one that refused is not tried first again")
	third.CreatedAt = now.Add(time.Hour)

	delete(nk.failures, first.ID.String())
	require.Equal(t, []string{first.ID.String()}, allocate(), "its turn comes again")
}

func TestFailedPrepareTimes(t *testing.T) {
	newID := func() MatchID { return MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"} }
	now := time.Now()

	f := failedPrepareTimes{at: make(map[MatchID]time.Time)}
	old, recent := newID(), newID()
	f.add(old, now)
	require.Equal(t, now, f.last(old, now.Add(FailedPrepareLifetime-time.Second)))
	require.Zero(t, f.last(old, now.Add(FailedPrepareLifetime)), "forgotten after its lifetime")
	require.Zero(t, f.last(recent, now), "never failed")

	f.add(recent, now.Add(FailedPrepareLifetime))
	require.Len(t, f.at, 1, "a new failure removes the old ones")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				id := newID()
				f.add(id, now)
				f.last(id, now)
			}
		})
	}
	wg.Wait()
}
