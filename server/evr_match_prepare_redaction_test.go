package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// preparedMatchNK has one guild and one free game server, and answers the signal
// that prepares a match on it with a label that has a player in it.
type preparedMatchNK struct {
	runtime.NakamaModule
	guild    *api.Group
	free     *MatchLabel
	prepared *MatchLabel
}

func newPreparedMatchNK(t *testing.T) *preparedMatchNK {
	free, prepared := newLocationTestLabel(t), newLocationTestLabel(t)
	free.LobbyType, free.Players = UnassignedLobby, nil
	free.GameServer.GroupIDs = []uuid.UUID{*free.GroupID}
	prepared.ID, prepared.GameServer = free.ID, free.GameServer
	return &preparedMatchNK{
		guild: &api.Group{Id: free.GroupID.String(), LangTag: GuildGroupLangTag, Metadata: "{}"},
		free:  free, prepared: prepared,
	}
}

func (n *preparedMatchNK) GroupsGetId(context.Context, []string) ([]*api.Group, error) {
	return []*api.Group{n.guild}, nil
}

func (n *preparedMatchNK) UserGroupsList(context.Context, string, int, *int, string) ([]*api.UserGroupList_UserGroup, string, error) {
	return []*api.UserGroupList_UserGroup{{Group: n.guild, State: wrapperspb.Int32(2)}}, "", nil
}

func (n *preparedMatchNK) MatchGet(context.Context, string) (*api.Match, error) {
	return matchesOf([]*MatchLabel{n.free})[0], nil
}

func (n *preparedMatchNK) MatchSignal(context.Context, string, string) (string, error) {
	return SignalResponse{Success: true, Payload: n.prepared.GetLabel()}.String(), nil
}

func TestPrepareMatchRPC_PlayerLocationNeedsPrivateDataAccess(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{DiscordBotUserID: uuid.Must(uuid.NewV4()).String()})
	inner := newPreparedMatchNK(t)
	nk := newOCCTestNakamaModule()
	nk.NakamaModule = inner
	payload := fmt.Sprintf(`{"id":%q,"mode":"echo_arena_private","guild_id":"300"}`, inner.free.ID.String())

	prepare := func(perms *UserPermissions) string {
		t.Helper()
		ctx := WithUserPermissions(matchRPCContext(inner.free.GameServer.OperatorID.String()), perms)
		out, err := PrepareMatchRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), openStubMembershipDB(t, true), nk, payload)
		require.NoError(t, err)
		require.Contains(t, out, testLocServerIP, "an allocator needs the server's endpoint")
		require.Contains(t, out, "player-one")
		return out
	}

	assertNoPlayerLocation(t, "match/prepare", prepare(&UserPermissions{IsGlobalOperator: true}))

	out := prepare(&UserPermissions{IsGlobalOperator: true, IsGlobalPrivateDataAccess: true})
	require.Contains(t, out, testLocPlayerIP)
	require.Contains(t, out, testLocPlayerGeoHash)
}

func TestAllocateCommand_AnswerHasNoPlayerLocation(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	inner := newPreparedMatchNK(t)
	occ := newOCCTestNakamaModule()
	occ.NakamaModule = inner
	g := newDiscordTestGateway(t, &discordTestNK{occTestNakamaModule: occ, botID: uuid.Must(uuid.NewV4()).String(), matches: matchesOf([]*MatchLabel{inner.free})})
	groupID := inner.free.GroupID.String()
	g.bot.db = openStubMembershipDB(t, true) // a global operator
	g.bot.guildGroupRegistry = seatTestGuildGroupRegistry(map[string]*GuildGroup{groupID: {Group: inner.guild, State: &GuildGroupState{GroupID: groupID}}})
	g.bot.cache.idcache.Store("300", groupID)
	g.bot.cache.idcache.Store("500", uuid.Must(uuid.NewV4()).String())

	g.events <- `{"op":0,"s":2,"t":"INTERACTION_CREATE","d":{"id":"1","application_id":"2","type":2,"token":"t","version":1,
		"guild_id":"300","channel_id":"400","member":{"user":{"id":"500","username":"u"}},"data":{"id":"9","name":"allocate","type":1}}}`

	for {
		var answer struct {
			Content string `json:"content"`
		}
		select {
		case body := <-g.answers:
			require.NoError(t, json.Unmarshal(body, &answer))
		case <-time.After(10 * time.Second):
			t.Fatal("no answer")
		}
		if answer.Content == "" { // the deferred answer
			continue
		}
		_, rest, found := strings.Cut(answer.Content, "```json\n")
		require.True(t, found, answer.Content)
		label, _, _ := strings.Cut(rest, "\n```")
		require.Contains(t, label, "player-one")
		require.Contains(t, label, testLocServerIP, "an allocator needs the server's endpoint")
		assertNoPlayerLocation(t, "/allocate", label)
		return
	}
}
