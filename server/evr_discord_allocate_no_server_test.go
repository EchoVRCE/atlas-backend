package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// allocateWorld is a bot with one allocator in two guilds, "home" (where the commands are used) and "other", and a third
// guild where the user is a plain member. The game servers are matches in the real match registry, so a search runs the
// real query.
type allocateWorld struct {
	*inviteTestNakama
	t        *testing.T
	registry *LocalMatchRegistry
	createFn RuntimeMatchCreateFunction
	list     *RuntimeGoNakamaModule
	groups   []*api.UserGroupList_UserGroup
	listErr  error
	refuse   map[string]string // what a server answers when it is asked to take a match
	labels   map[string]*MatchLabel

	bot                *DiscordAppBot
	logs               *observer.ObservedLogs
	home, other, plain string
}

func (w *allocateWorld) UserGroupsList(context.Context, string, int, *int, string) ([]*api.UserGroupList_UserGroup, string, error) {
	return w.groups, "", nil
}

func (w *allocateWorld) MatchList(ctx context.Context, limit int, authoritative bool, label string, minSize, maxSize *int, query string) ([]*api.Match, error) {
	if w.listErr != nil && !strings.Contains(query, "region_codes") {
		return nil, w.listErr
	}
	return w.list.MatchList(ctx, limit, authoritative, label, minSize, maxSize, query)
}

func (w *allocateWorld) MatchSignal(_ context.Context, id string, _ string) (string, error) {
	response := SignalResponse{Message: w.refuse[id]}
	if response.Message == "" {
		response = SignalResponse{Success: true, Payload: w.labels[id].GetLabel()}
	}
	b, err := json.Marshal(response)
	return string(b), err
}

const allocateGuildID = "100000000000000002"

func newAllocateWorld(t *testing.T) *allocateWorld {
	t.Helper()
	registry, createFn, err := createTestMatchRegistry(t, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { registry.Stop(0) })

	w := &allocateWorld{
		inviteTestNakama: newInviteTestNakama(), t: t, registry: registry, createFn: createFn,
		list: &RuntimeGoNakamaModule{matchRegistry: registry}, refuse: map[string]string{}, labels: map[string]*MatchLabel{},
	}
	guild := func(allocator bool) (string, *GuildGroup) {
		gg := seatTestGuildGroup(uuid.Must(uuid.NewV4()).String(), "g", false)
		gg.RoleMap.Allocator = "allocator-role"
		if allocator {
			gg.State.RoleCache = map[string]map[string]bool{"allocator-role": {userA: true}}
		}
		w.groups = append(w.groups, &api.UserGroupList_UserGroup{
			Group: &api.Group{Id: gg.Group.Id, LangTag: GuildGroupLangTag},
			State: wrapperspb.Int32(int32(api.UserGroupList_UserGroup_MEMBER)),
		})
		return gg.Group.Id, gg
	}
	var home, other, plain *GuildGroup
	w.home, home = guild(true)
	w.other, other = guild(true)
	w.plain, plain = guild(false)

	cache := &DiscordIntegrator{idcache: &MapOf[string, string]{}}
	cache.idcache.Store(allocateGuildID, w.home)
	cache.idcache.Store("100000000000000003", userA)
	core, logs := observer.New(zapcore.InfoLevel)
	w.logs = logs
	w.bot = &DiscordAppBot{
		nk: w, logger: NewRuntimeGoLogger(zap.New(core)), cache: cache,
		guildGroupRegistry: seatTestGuildGroupRegistry(map[string]*GuildGroup{w.home: home, w.other: other, w.plain: plain}),
	}
	return w
}

// server adds a game server with these region codes and returns its match ID.
func (w *allocateWorld) server(extIP, groupID string, busy bool, regions ...string) string {
	w.t.Helper()
	return w.serverIn("", "", "", extIP, groupID, busy, regions...)
}

// serverIn is server for one whose place is known. The place's codes are among its region codes only when given.
func (w *allocateWorld) serverIn(country, region, city, extIP, groupID string, busy bool, regions ...string) string {
	w.t.Helper()
	label := &MatchLabel{
		ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "node"},
		LobbyType: UnassignedLobby,
		Mode:      evr.ModeUnloaded,
		GameServer: &GameServerPresence{
			Endpoint:    evr.Endpoint{ExternalIP: net.ParseIP(extIP), Port: 6792},
			GroupIDs:    []uuid.UUID{uuid.FromStringOrNil(groupID)},
			RegionCodes: regions,
			CountryCode: country, Region: region, City: city,
		},
	}
	if busy {
		label.LobbyType, label.Mode = PrivateLobby, evr.ModeArenaPrivate
	}
	id, err := w.registry.CreateMatchWithID(context.Background(), label.ID.UUID, w.createFn, "go", map[string]any{"label": label.GetLabel()})
	require.NoError(w.t, err)
	require.Equal(w.t, label.ID.String(), id)
	w.registry.FlushPendingLabelUpdates()
	w.labels[id] = label
	return id
}

// pinged records that the user measured these servers.
func (w *allocateWorld) pinged(rtts map[string]time.Duration) {
	(&regionTestNakama{inviteTestNakama: w.inviteTestNakama}).history(userA, rtts)
}

func (w *allocateWorld) ctx() context.Context {
	return context.WithValue(context.Background(), contextKeyUserPermissions{}, &UserPermissions{})
}

func (w *allocateWorld) allocate(region string) (*MatchLabel, error) {
	label, _, err := w.bot.handleAllocateMatch(w.ctx(), w.bot.logger, userA, allocateGuildID, region, evr.ModeArenaPrivate, evr.LevelArena, time.Now(), "", ClassificationNone)
	return label, err
}

// failedLine is the one "Failed to allocate game server" line.
func (w *allocateWorld) failedLine() map[string]any {
	w.t.Helper()
	lines := w.logs.FilterMessage("Failed to allocate game server").All()
	require.Len(w.t, lines, 1)
	require.Equal(w.t, zapcore.WarnLevel, lines[0].Level)
	return lines[0].ContextMap()
}

// noneMatch is what a caller branches on: the error says why without its text being read.
func noneMatch(t *testing.T, err error) bool {
	t.Helper()
	require.ErrorIs(t, err, ErrMatchmakingNoAvailableServers)
	require.Equal(t, ServerFindFailed, LobbyErrorCode(err))
	require.True(t, isExpectedUserError(err))
	var reason interface {
		error
		NoneMatch() bool
	}
	require.True(t, errors.As(err, &reason), "%v does not say why", err)
	return reason.NoneMatch()
}

func TestAllocate_NoServerOfTheGuildsHasTheRegion(t *testing.T) {
	w := newAllocateWorld(t)
	w.serverIn("US", "TX", "Dallas", "198.51.100.1", w.home, false, "default", "0xc633640100001a88", "us-tx-dallas", "us-tx", "us")
	w.serverIn("US", "CA", "Los Angeles", "198.51.100.2", w.other, true, "us-ca-losangeles", "us-ca", "us")
	w.server("198.51.100.3", w.plain, false, "default", "fastword") // not a guild the user can allocate in

	_, err := w.allocate("fastword")
	assert.True(t, noneMatch(t, err))
	assert.Contains(t, err.Error(), "no server attached to this guild")
	assert.Contains(t, err.Error(), "has the region `fastword`")
	assert.True(t, strings.HasSuffix(err.Error(), ". Regions with servers: `us`, `us-ca-losangeles`, `us-tx-dallas`"), err.Error())

	line := w.failedLine()
	assert.EqualValues(t, "fastword", line["region_asked"])
	assert.EqualValues(t, 2, line["servers_in_guilds"])
	assert.EqualValues(t, 0, line["servers_in_region"])
	assert.EqualValues(t, 0, line["servers_free"])
}

// The regions named are the places of the servers. What a host typed can be a team's word, an address or an account.
func TestAllocate_RegionsNamedAreNeverWhatAHostTyped(t *testing.T) {
	typed := []string{"scrimword", "ip-198-51-100-1", "198.51.100.1", "c6336401", "0xc633640100001a88", "id100000000000000009",
		"100000000000000009", "00000000-0000-4000-8000-000000000009"}

	w := newAllocateWorld(t)
	w.serverIn("US", "TX", "Dallas", "198.51.100.1", w.home, false, append([]string{"default", "us-tx-dallas"}, typed...)...)
	_, err := w.allocate("fastword")
	assert.True(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "has the region `fastword`. Regions with servers: `us-tx-dallas`"), err.Error())

	// Nothing but typed words, and a place that is not among the server's region codes: no list.
	w = newAllocateWorld(t)
	w.serverIn("US", "TX", "Dallas", "198.51.100.1", w.home, false, append([]string{"default"}, typed...)...)
	_, err = w.allocate("fastword")
	assert.True(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "has the region `fastword`"), err.Error())
}

// /create requires the default pool and any member can run it: a server outside the pool is not named.
func TestAllocate_RegionsNamedAreOfTheDefaultPoolWhenItIsRequired(t *testing.T) {
	w := newAllocateWorld(t)
	w.serverIn("US", "TX", "Dallas", "198.51.100.1", w.home, false, "default", "teamword", "us-tx-dallas")
	w.serverIn("DE", "HE", "Frankfurt", "198.51.100.2", w.home, false, "private", "de-he-frankfurt")

	_, err := LobbyGameServerAllocate(w.ctx(), w.bot.logger, w, []string{w.home}, nil, &MatchSettings{Mode: evr.ModeArenaPrivate},
		[]string{"fastword"}, true, true, "", nil)
	assert.True(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "no public server attached to this guild has the region `fastword`. Regions with servers: `us-tx-dallas`"), err.Error())
}

func TestAllocate_AtMostFiveRegionsAreNamed(t *testing.T) {
	w := newAllocateWorld(t)
	for i, city := range []string{"Gary", "Fargo", "Erie", "Dover", "Chico", "Boise", "Akron"} {
		w.serverIn("US", "", city, fmt.Sprintf("198.51.100.%d", i+1), w.home, false, "default", "us-"+strings.ToLower(city))
	}
	w.serverIn("US", "", "Gary", "198.51.100.9", w.home, false, "default", "us-gary") // two there: named first

	_, err := w.allocate("fastword")
	assert.True(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), ". Regions with servers: `us-gary`, `us-akron`, `us-boise`, `us-chico`, `us-dover`"), err.Error())
}

// The region is what the user typed: it cannot end its own quotes, and a long one is cut.
func TestAllocate_TypedRegionInTheMessage(t *testing.T) {
	for _, tc := range []struct{ name, region, want string }{
		{"back-quotes", "fast` **word** `", "has the region `fast **word** `"},
		{"as long as a server's code can be", strings.Repeat("a", RegionCodeMaxLength), "has the region `" + strings.Repeat("a", RegionCodeMaxLength) + "`"},
		{"longer", strings.Repeat("é", RegionCodeMaxLength+1), "has the region `" + strings.Repeat("é", RegionCodeMaxLength) + "...`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAllocateWorld(t)
			_, err := w.allocate(tc.region)
			assert.True(t, noneMatch(t, err))
			assert.True(t, strings.HasSuffix(err.Error(), tc.want), err.Error())
		})
	}
}

func TestAllocate_NoServerInTheGuildsAtAll(t *testing.T) {
	w := newAllocateWorld(t)
	w.server("198.51.100.3", w.plain, false, "default", "fastword")

	_, err := w.allocate("fastword")
	assert.True(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "has the region `fastword`"), err.Error())
	assert.EqualValues(t, 0, w.failedLine()["servers_in_guilds"])
}

func TestAllocate_EveryServerInTheRegionIsBusy(t *testing.T) {
	w := newAllocateWorld(t)
	w.server("198.51.100.1", w.home, true, "default", "fastword")
	w.server("198.51.100.2", w.home, true, "default", "fastword")
	w.server("198.51.100.3", w.other, true, "fastword")
	w.server("198.51.100.4", w.home, false, "default", "us-ca-losangeles")

	_, err := w.allocate("fastword")
	assert.False(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "3 servers match the region `fastword` and none is free"), err.Error())

	line := w.failedLine()
	assert.EqualValues(t, "fastword", line["region_asked"])
	assert.EqualValues(t, 4, line["servers_in_guilds"])
	assert.EqualValues(t, 3, line["servers_in_region"])
	assert.EqualValues(t, 0, line["servers_free"])
}

// An idle server that a later step removes: here it refuses the match.
func TestAllocate_NoServerInTheRegionCanTakeTheMatch(t *testing.T) {
	w := newAllocateWorld(t)
	w.server("198.51.100.1", w.home, true, "default", "fastword")
	w.refuse[w.server("198.51.100.2", w.home, false, "default", "fastword")] = "already prepared"

	_, err := w.allocate("fastword")
	assert.False(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "2 servers match the region `fastword` and none is free for this match (1 busy)"), err.Error())

	line := w.failedLine()
	assert.EqualValues(t, 2, line["servers_in_region"])
	assert.EqualValues(t, 1, line["servers_free"])
}

func TestAllocate_ServerExcludedFromTheSearchIsNotFree(t *testing.T) {
	w := newAllocateWorld(t)
	w.server("198.51.100.1", w.home, false, "default", "fastword")

	_, err := LobbyGameServerAllocate(w.ctx(), w.bot.logger, w, []string{w.home}, nil, &MatchSettings{Mode: evr.ModeArenaPrivate},
		[]string{"fastword"}, false, true, "", []string{"198.51.100.1"})
	assert.False(t, noneMatch(t, err))
	assert.True(t, strings.HasSuffix(err.Error(), "1 server matches the region `fastword` and none is free for this match (0 busy)"), err.Error())
}

// When the servers cannot be counted the error gives no reason rather than a wrong one.
func TestAllocate_NoReasonWhenTheServersCannotBeCounted(t *testing.T) {
	w := newAllocateWorld(t)
	w.listErr = errors.New("index closed")

	_, err := w.allocate("fastword")
	require.ErrorIs(t, err, ErrMatchmakingNoAvailableServers)
	assert.True(t, strings.HasSuffix(err.Error(), ErrMatchmakingNoAvailableServers.Error()), err.Error())
	assert.NotContains(t, w.failedLine(), "servers_in_guilds")
}

// The game client is sent 64 bytes of the message. Its searches require no region.
func TestAllocate_NoServerMessagesWithoutARegionFitTheGameClient(t *testing.T) {
	const fieldSize = 64
	for _, tc := range []struct {
		name        string
		defaultPool bool
		setup       func(w *allocateWorld)
		want        string
	}{
		{"no server", false, func(*allocateWorld) {}, "no server is attached to this guild"},
		{"none in the default pool", true, func(w *allocateWorld) { w.server("198.51.100.1", w.home, false, "private") }, "no public server is attached to this guild"},
		{"all busy", true, func(w *allocateWorld) { w.server("198.51.100.1", w.home, true, "default") }, "1 server matches and none is free"},
		{"refused", true, func(w *allocateWorld) {
			w.server("198.51.100.1", w.home, true, "default")
			w.refuse[w.server("198.51.100.2", w.home, false, "default")] = "already prepared"
		}, "2 servers match and none is free for this match (1 busy)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAllocateWorld(t)
			tc.setup(w)
			_, err := LobbyGameServerAllocate(w.ctx(), w.bot.logger, w, []string{w.home}, nil, &MatchSettings{Mode: evr.ModeArenaPrivate},
				[]string{"us"}, tc.defaultPool, false, "", nil)
			var lobbyErr LobbyError
			require.True(t, errors.As(err, &lobbyErr))
			assert.Equal(t, tc.want, lobbyErr.Message())
			assert.Less(t, len(lobbyErr.Message()), fieldSize)
		})
	}
}

func TestAllocate_DefaultOrNoRegionPicksTheBestServer(t *testing.T) {
	for _, region := range []string{"default", ""} {
		t.Run(fmt.Sprintf("region %q", region), func(t *testing.T) {
			w := newAllocateWorld(t)
			w.server("198.51.100.1", w.home, false, "default", "us-ca-losangeles")
			near := w.server("198.51.100.2", w.home, false, "default", "us-tx-dallas")
			w.server("198.51.100.3", w.home, false, "private", "us-tx-dallas") // nearest, and not in the default pool
			w.pinged(map[string]time.Duration{
				"198.51.100.1": 180 * time.Millisecond, "198.51.100.2": 40 * time.Millisecond, "198.51.100.3": 10 * time.Millisecond,
			})

			label, err := w.allocate(region)
			require.NoError(t, err)
			assert.Equal(t, near, label.ID.String())
		})
	}
}

// Without a region the server is one of this guild, as for /create. A region asked for by name is looked for in every guild
// the user allocates in.
func TestAllocate_DefaultRegionIsThisGuildsServers(t *testing.T) {
	for _, region := range []string{"default", ""} {
		t.Run(fmt.Sprintf("region %q", region), func(t *testing.T) {
			rtts := map[string]time.Duration{"198.51.100.1": 90 * time.Millisecond, "198.51.100.2": 10 * time.Millisecond}

			w := newAllocateWorld(t)
			here := w.server("198.51.100.1", w.home, false, "default", "us-tx-dallas")
			w.server("198.51.100.2", w.other, false, "default", "us-tx-dallas")
			w.pinged(rtts)
			label, err := w.allocate(region)
			require.NoError(t, err)
			assert.Equal(t, here, label.ID.String())

			w = newAllocateWorld(t)
			w.server("198.51.100.1", w.home, true, "default", "us-tx-dallas")
			there := w.server("198.51.100.2", w.other, false, "default", "us-tx-dallas")
			w.pinged(rtts)
			_, err = w.allocate(region)
			require.Error(t, err)
			assert.False(t, noneMatch(t, err))
			assert.True(t, strings.HasSuffix(err.Error(), "1 server matches and none is free"), err.Error())
			assert.EqualValues(t, 1, w.failedLine()["servers_in_guilds"])

			label, err = w.allocate("us-tx-dallas")
			require.NoError(t, err)
			assert.Equal(t, there, label.ID.String())
		})
	}
}

func TestAllocate_DefaultRegionNeedsTheDefaultPool(t *testing.T) {
	w := newAllocateWorld(t)
	w.server("198.51.100.3", w.home, false, "private", "us-tx-dallas")

	_, err := w.allocate("default")
	assert.True(t, noneMatch(t, err))
	assert.Contains(t, err.Error(), "no public server is attached to this guild")
	line := w.failedLine()
	assert.EqualValues(t, "default", line["region_asked"])
	assert.EqualValues(t, 1, line["servers_in_guilds"])

	// Asked for by name, the same server is found.
	label, err := w.allocate("us-tx-dallas")
	require.NoError(t, err)
	assert.Equal(t, "198.51.100.3", label.GameServer.Endpoint.ExternalIP.String())
}

// discordAnswers is Discord's side of one interaction: it takes one first response and refuses a second, and an edit
// needs a first response to edit.
type discordAnswers struct {
	responded bool
	edits     []discordgo.WebhookEdit
}

func (d *discordAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	status, answer := http.StatusOK, "{}"
	switch {
	case strings.HasSuffix(r.URL.Path, "/callback"):
		if d.responded {
			status, answer = http.StatusBadRequest, `{"code": 40060, "message": "Interaction has already been acknowledged."}`
		}
		d.responded = true
	case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/messages/@original"):
		if !d.responded {
			status, answer = http.StatusNotFound, `{"code": 10015, "message": "Unknown Webhook"}`
			break
		}
		var edit discordgo.WebhookEdit
		if err := json.NewDecoder(r.Body).Decode(&edit); err != nil {
			return nil, err
		}
		d.edits = append(d.edits, edit)
	default:
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
		Body: io.NopCloser(strings.NewReader(answer))}, nil
}

// Both commands that offer other regions have their interaction acknowledged before they run.
func TestRegionFallbackReplyEditsTheDeferredResponse(t *testing.T) {
	for _, command := range []string{"allocate", "create"} {
		t.Run(command, func(t *testing.T) {
			w := newAllocateWorld(t)
			discord := &discordAnswers{}
			dg, err := discordgo.New("Bot test")
			require.NoError(t, err)
			dg.Client = &http.Client{Transport: discord}
			w.bot.dg = dg
			i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
				ID: "1", AppID: "2", Token: "token", Type: discordgo.InteractionApplicationCommand, GuildID: allocateGuildID,
				Data:   discordgo.ApplicationCommandInteractionData{Name: command},
				Member: &discordgo.Member{User: &discordgo.User{ID: "100000000000000003"}},
			}}

			err = w.bot.handleInteractionApplicationCommand(w.ctx(), w.bot.logger, dg, i, command,
				func(_ context.Context, _ runtime.Logger, s *discordgo.Session, i *discordgo.InteractionCreate, _ *discordgo.User, _ *discordgo.Member, _, _ string) error {
					return w.bot.presentRegionFallbackOptions(s, i, &RegionFallbackInfo{}, command, "fastword", evr.ModeArenaPrivate, evr.LevelArena, time.Now())
				})
			require.NoError(t, err)
			require.Len(t, discord.edits, 1)
			require.NotNil(t, discord.edits[0].Embeds)
			require.Len(t, *discord.edits[0].Embeds, 1)
			assert.Contains(t, (*discord.edits[0].Embeds)[0].Description, "fastword")
		})
	}
}
