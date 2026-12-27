package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
)

// runMatches gives the rig the real match registry and match handler: a server that registers from then on gets the match
// it waits in, as on a running service.
func (r *registrationRig) runMatches(t *testing.T) *LocalMatchRegistry {
	t.Helper()
	nk := r.nk
	router := NewLocalMessageRouter(nk.sessionRegistry, nk.tracker, &protojson.MarshalOptions{})
	registry := NewLocalMatchRegistry(zap.NewNop(), zap.NewNop(), nk.config, nk.sessionRegistry, nk.tracker, router, nk.metrics, nk.node).(*LocalMatchRegistry)
	t.Cleanup(func() { registry.Stop(0) })
	provider := NewMatchProvider()
	provider.RegisterCreateFn("go", func(ctx context.Context, logger *zap.Logger, id uuid.UUID, node string, stopped *atomic.Bool, name string) (RuntimeMatchCore, error) {
		match, err := NewEvrMatch(ctx, NewRuntimeGoLogger(logger), nk.db, nk)
		if err != nil {
			return nil, err
		}
		return NewRuntimeGoMatchCore(logger, name, registry, router, id, node, "", stopped, nk.db, nil, nk, match)
	})
	r.tracker.SetMatchJoinListener(registry.Join)
	r.tracker.SetMatchLeaveListener(registry.Leave)
	nk.matchRegistry, nk.matchCreateFn = registry, provider.CreateMatch
	return registry
}

// A guild with more game servers than one list used to read (100), registered over real sockets. All but one get a match,
// and the free one is the last of the guild's matches in the order a list has them.
func TestAllServersOfALargeGuildAreSeen(t *testing.T) {
	const servers = 130
	rig := newRegistrationRig(t, zap.NewNop())
	registry := rig.runMatches(t)
	ctx, logger := context.Background(), NewRuntimeGoLogger(zap.NewNop())

	for i := range servers {
		conn, _, err := websocket.DefaultDialer.Dial(rig.url, http.Header{"Authorization": {"Bearer " + rig.token}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		frame := legacyRegistrationFrame(uint64(0x5EB4_0000_0000_0001+i), net.IPv4(192, 168, 1, 5), rig.port)
		require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, frame))
	}
	// Registered: each has the match it waits in.
	var matches []*api.Match
	inGuild := "+label.broadcaster.group_ids:" + Query.CreateMatchPattern([]string{rig.guild.String()})
	require.Eventually(t, func() bool {
		registry.FlushPendingLabelUpdates()
		var err error
		matches, err = rig.nk.MatchList(ctx, 2*servers, true, "", nil, nil, inGuild)
		return err == nil && len(matches) == servers
	}, 30*time.Second, 100*time.Millisecond)

	// The lists: the regions a player can choose from, with their servers, and the match list of the portal and the bots.
	regions, err := regionsFor(ctx, logger, rig.nk, rig.host.String(), rig.guild.String())
	require.NoError(t, err)
	inRegions := 0
	for _, region := range regions.All {
		inRegions += region.Total
	}
	assert.Equal(t, servers, inRegions)
	list, err := MatchRPC(matchRPCContext(rig.host.String()), logger, rig.nk.db, rig.nk, "")
	require.NoError(t, err)
	var response struct {
		Labels []json.RawMessage `json:"labels"`
	}
	require.NoError(t, json.Unmarshal([]byte(list), &response))
	assert.Len(t, response.Labels, servers)

	// The allocation: the one free server.
	settings := &MatchSettings{Mode: evr.ModeArenaPublic, Level: evr.LevelArena, GroupID: rig.guild, SpawnedBy: rig.host.String(), StartTime: time.Now()}
	for _, m := range matches[:servers-1] {
		_, err := LobbyPrepareSession(ctx, rig.nk, MatchIDFromStringOrNil(m.MatchId), settings)
		require.NoError(t, err)
	}
	registry.FlushPendingLabelUpdates()
	label, err := LobbyGameServerAllocate(ctx, logger, rig.nk, []string{rig.guild.String()}, nil, settings, nil, false, false, "", nil)
	require.NoError(t, err)
	require.Equal(t, matches[servers-1].MatchId, label.ID.String())
}
