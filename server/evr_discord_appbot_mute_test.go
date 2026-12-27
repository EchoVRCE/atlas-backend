package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// muteBotNK adds to muteNK what a lookup reads: accounts, group memberships and the display name index.
type muteBotNK struct {
	*muteNK
	discordIDs map[string]string // user id -> discord id
	groups     []*api.Group      // everyone is a member of all of them
}

func (n *muteBotNK) MetricsCounterAdd(string, map[string]string, int64) {}

func (n *muteBotNK) AccountGetId(_ context.Context, userID string) (*api.Account, error) {
	return &api.Account{CustomId: n.discordIDs[userID], User: &api.User{Id: userID, Username: "user-" + n.discordIDs[userID],
		Metadata: "{}", CreateTime: timestamppb.Now(), UpdateTime: timestamppb.Now()}}, nil
}

func (n *muteBotNK) UserGroupsList(context.Context, string, int, *int, string) ([]*api.UserGroupList_UserGroup, string, error) {
	var out []*api.UserGroupList_UserGroup
	for _, g := range n.groups {
		out = append(out, &api.UserGroupList_UserGroup{Group: g, State: wrapperspb.Int32(int32(api.UserGroupList_UserGroup_MEMBER))})
	}
	return out, "", nil
}

func (n *muteBotNK) StorageIndexList(context.Context, string, string, string, int, []string, string) (*api.StorageObjects, string, error) {
	return &api.StorageObjects{}, "", nil
}

// muteBot is the bot with two guilds, a moderator of the first, and a target. Its Discord keeps every message.
type muteBot struct {
	*DiscordAppBot
	t              *testing.T
	nk             *muteBotNK
	mod, target    *discordgo.User
	modID          string
	targetID       string
	groupA, groupB string
	sent           map[string][]discordgo.MessageSend // channel id -> messages
	lookup         []*discordgo.MessageEmbed          // the last answer to an interaction
}

func (b *muteBot) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	_, path, _ := strings.Cut(r.URL.Path, "/api/v"+discordgo.APIVersion+"/")
	parts := strings.Split(path, "/")
	switch parts[0] {
	case "channels":
		var m discordgo.MessageSend
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, err
		}
		b.sent[parts[1]] = append(b.sent[parts[1]], m)
	case "webhooks":
		var m struct {
			Embeds []*discordgo.MessageEmbed `json:"embeds"`
		}
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, err
		}
		b.lookup = m.Embeds
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
		Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func newMuteBot(t *testing.T) *muteBot {
	withServiceSettings(t, &ServiceSettingsData{})
	b := &muteBot{t: t, sent: map[string][]discordgo.MessageSend{}, modID: newUserID(), targetID: newUserID(),
		mod: &discordgo.User{ID: "1001", Username: "mod"}, target: &discordgo.User{ID: "1002", Username: "loud"}}
	b.nk = &muteBotNK{muteNK: newMuteNK(), discordIDs: map[string]string{b.modID: b.mod.ID, b.targetID: b.target.ID}}

	registry := newTestGuildGroupRegistry()
	ids := &MapOf[string, string]{}
	for name, dst := range map[string]*string{"A": &b.groupA, "B": &b.groupB} {
		id := uuid.Must(uuid.NewV4())
		*dst = id.String()
		gg := newTestGuildGroup(id, "")
		if name == "A" {
			gg = newTestGuildGroup(id, b.modID)
		}
		gg.GuildID, gg.Group.Name, gg.Group.LangTag = "guild-"+name, "Guild "+name, GuildGroupLangTag
		gg.AuditChannelID, gg.EnforcementNoticeChannelID = "audit-"+name, "notice-"+name
		registry.Add(gg)
		b.nk.groups = append(b.nk.groups, gg.Group)
		ids.Store(gg.GuildID, id.String())
	}
	for userID, discordID := range b.nk.discordIDs {
		ids.Store(userID, discordID)
		ids.Store(discordID, userID)
	}

	dg, err := discordgo.New("Bot test")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: b}
	b.DiscordAppBot = &DiscordAppBot{ctx: context.Background(), dg: dg, nk: b.nk, guildGroupRegistry: registry, cache: &DiscordIntegrator{idcache: ids, guildGroupRegistry: registry}}
	return b
}

func (b *muteBot) mute(groupID, duration, reason string) {
	b.t.Helper()
	_, err := b.mutePlayer(context.Background(), NewRuntimeGoLogger(zap.NewNop()), b.mod, b.modID, groupID, b.target, duration, reason, false)
	require.NoError(b.t, err)
}

// look is the text of the embeds that a caller gets, by title. The options come from the caller's roles, as in the command.
func (b *muteBot) look(caller *discordgo.User, callerID string, operator bool, opts *UserProfileRequestOptions) map[string]string {
	b.t.Helper()
	ctx := context.WithValue(context.Background(), contextKeyUserPermissions{}, &UserPermissions{IsGlobalOperator: operator})
	groups, err := GuildUserGroupsList(ctx, b.nk, b.guildGroupRegistry, callerID)
	require.NoError(b.t, err)
	if opts == nil {
		o := lookupProfileOptions(ResolveCallerGuildAccess(ctx, nil, callerID, b.groupA, groups), callerID)
		o.IncludeCurrentMatchesEmbed = false // needs a session registry
		opts = &o
	}
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{AppID: "app", Token: "token", GuildID: "guild-A", Member: &discordgo.Member{User: caller}}}
	b.lookup = nil
	require.NoError(b.t, b.handleProfileRequest(ctx, NewRuntimeGoLogger(zap.NewNop()), b.nk, b.dg, i, b.target, *opts))
	require.NotEmpty(b.t, b.lookup)
	out := map[string]string{}
	for _, e := range b.lookup {
		text := ""
		for _, f := range e.Fields {
			text += f.Name + "\n" + f.Value + "\n"
		}
		out[e.Title] += text
	}
	return out
}

func requireNoMuteShown(t *testing.T, embeds map[string]string) {
	t.Helper()
	for title, text := range embeds {
		require.NotContains(t, title, "Mute")
		require.NotContains(t, text, "being loud")
	}
}

// A mute and its lift are logged where the guild's suspensions are, and only in that guild.
func TestMuteIsLoggedInTheEnforcementNoticeChannel(t *testing.T) {
	b := newMuteBot(t)

	b.mute(b.groupA, "0", "")
	require.Empty(t, b.sent["notice-A"], "nothing was lifted")

	b.mute(b.groupA, "2h", "being loud")
	require.Len(t, b.sent["notice-A"], 1)
	m := b.sent["notice-A"][0]
	require.NotNil(t, m.AllowedMentions)
	require.Empty(t, m.AllowedMentions.Parse, "nobody is pinged")
	e := m.Embeds[0]
	require.Equal(t, "Server Mute", e.Title)
	require.Contains(t, e.Author.Name, "mod")
	require.Contains(t, e.Description, "<@!1002>")
	require.Len(t, e.Fields, 1)
	require.Equal(t, "Guild A", e.Fields[0].Name)
	for _, want := range []string{"by <@!1001>", "**2h**", "expires <t:", "`being loud`"} {
		require.Contains(t, e.Fields[0].Value, want)
	}

	b.mute(b.groupA, "1h", "")
	e = b.sent["notice-A"][1].Embeds[0]
	require.Contains(t, e.Fields[0].Value, "no reason given")
	require.Equal(t, "Replaces", e.Fields[1].Name)
	require.Contains(t, e.Fields[1].Value, "being loud")

	b.mute(b.groupA, "0", "appealed")
	e = b.sent["notice-A"][2].Embeds[0]
	require.Equal(t, "Lifted Server Mute", e.Title)
	require.Contains(t, e.Fields[0].Value, "by <@!1001>")
	require.Contains(t, e.Fields[0].Value, "appealed")
	require.Equal(t, "Lifted Mute", e.Fields[1].Name)

	require.Len(t, b.sent["audit-A"], 3, "the audit channel still gets its messages")
	require.Empty(t, b.sent["notice-B"])
	require.Empty(t, b.sent["audit-B"])
}

// A guild that logs no suspensions gets no mute notice; the mute works all the same.
func TestMuteWithoutAnEnforcementNoticeChannel(t *testing.T) {
	b := newMuteBot(t)
	b.guildGroupRegistry.Get(b.groupA).EnforcementNoticeChannelID = ""
	b.mute(b.groupA, "2h", "being loud")
	require.Len(t, b.sent, 1)
	require.Len(t, b.sent["audit-A"], 1)
}

// A mute shows in /lookup in a section of its own, to those who see suspensions there and nobody else.
func TestLookupShowsMutesToModeratorsOnly(t *testing.T) {
	b := newMuteBot(t)
	b.mute(b.groupA, "2h", "being loud")
	b.mute(b.groupB, "3h", "being loud in B")

	embeds := b.look(b.mod, b.modID, false, nil)
	section := embeds["🔇 Active Server Mute"]
	require.Contains(t, section, "Guild A")
	require.Contains(t, section, "`being loud`")
	require.Contains(t, section, "by <@!1001>")
	require.NotContains(t, section, "Guild B", "another guild's mute stays there")
	require.NotContains(t, section, "being loud in B")
	require.NotContains(t, embeds, "Enforcement History", "a mute is not a suspension")
	require.NotContains(t, embeds, "⚠️ Active Enforcement Actions")

	// Global operators see every guild's, as with suspensions.
	section = b.look(b.mod, b.modID, true, nil)["🔇 Active Server Mute"]
	require.Contains(t, section, "Guild A")
	require.Contains(t, section, "Guild B")

	// Neither a player nor the muted player themselves sees them.
	playerID, player := newUserID(), &discordgo.User{ID: "1003", Username: "player"}
	b.nk.discordIDs[playerID] = player.ID
	b.cache.idcache.Store(player.ID, playerID)
	requireNoMuteShown(t, b.look(player, playerID, false, nil))
	requireNoMuteShown(t, b.look(b.target, b.targetID, false, nil))
	// Nor in /whoami, which shows a player their own suspensions.
	requireNoMuteShown(t, b.look(b.target, b.targetID, false, &UserProfileRequestOptions{IncludeSuspensionsEmbed: true, IncludeAllGuilds: true}))

	b.mute(b.groupA, "0", "")
	section = b.look(b.mod, b.modID, false, nil)["Server Mutes"]
	require.Contains(t, section, "lifted by <@!1001>")
}

// Whoever sees suspensions in /lookup sees mutes, and the other way round.
func TestLookupMuteAccessIsSuspensionAccess(t *testing.T) {
	for _, access := range []CallerGuildAccess{{}, {IsAllocator: true, IsServerHost: true}, {IsEnforcer: true}, {IsEnforcer: true, IsAuditor: true}, {IsEnforcer: true, IsAuditor: true, IsGlobalOperator: true}} {
		opts := lookupProfileOptions(access, "caller")
		require.Equal(t, access.IsEnforcer, opts.IncludeSuspensionsEmbed)
		require.Equal(t, opts.IncludeSuspensionsEmbed, opts.IncludeServerMutesEmbed)
	}
}

// A long history is cut to its newest records, and an active mute is always among them.
func TestLookupMuteHistoryIsBounded(t *testing.T) {
	now := time.Now()
	j := NewServerMuteJournal("u")
	for range lookupServerMutesShown + 3 {
		j.Add("g", "mod", "1", strings.Repeat("r", serverMuteReasonMaxLen), time.Hour, false, now)
	}
	w := &WhoAmI{GroupID: "g", opts: UserProfileRequestOptions{IncludeInactiveSuspensions: true}}
	id := func(s string) string { return s }
	e := w.createServerMutesEmbed(j, id, id)
	require.Len(t, e.Fields, 2)
	require.Equal(t, lookupServerMutesShown+1, strings.Count(e.Fields[0].Value, "for **"))
	require.Equal(t, "and 2 more", e.Fields[1].Value)
	require.Nil(t, w.createServerMutesEmbed(NewServerMuteJournal("u"), id, id))
}

// A mute leaves no enforcement record, so nothing that asks for suspensions finds one: not matchmaking, not the history.
func TestMuteIsNotASuspension(t *testing.T) {
	b := newMuteBot(t)
	b.mute(b.groupA, "2h", "being loud")

	require.NotContains(t, b.nk.storage, b.targetID+"/"+StorageCollectionEnforcementJournal+"/"+StorageKeyEnforcementJournal)
	journals, err := EnforcementJournalsLoad(context.Background(), runtime.NakamaModule(b.nk), []string{b.targetID})
	require.NoError(t, err)
	require.Empty(t, journals)
	active, err := CheckEnforcementSuspensions(journals, map[string][]string{b.groupA: {}}, nil)
	require.NoError(t, err)
	require.Empty(t, active)
	require.False(t, b.guildGroupRegistry.Get(b.groupA).IsSuspended(b.targetID, nil))
}

// A moderator sees the active suspensions of their own guild only; a global operator, and the player in /whoami, see all.
func TestLookupShowsNoOtherGuildsActiveSuspensions(t *testing.T) {
	b := newMuteBot(t)
	suspend := func(groupIDs ...string) {
		j := NewGuildEnforcementJournal(b.targetID)
		for _, groupID := range groupIDs {
			j.AddRecordWithOptions(groupID, b.modID, b.mod.ID, "notice of "+b.guildGroupRegistry.Get(groupID).Name(), "", "", false, false, false, time.Hour, "", "", "")
		}
		require.NoError(t, StorableWrite(context.Background(), b.nk, b.targetID, j))
	}
	const active = "⚠️ Active Enforcement Actions"

	suspend(b.groupB)
	for title, text := range b.look(b.mod, b.modID, false, nil) {
		require.NotEqual(t, active, title)
		require.NotContains(t, text, "notice of Guild B")
		require.NotContains(t, text, b.groupB)
	}

	suspend(b.groupA, b.groupB)
	section := b.look(b.mod, b.modID, false, nil)[active]
	require.Contains(t, section, "ACTIVE ENFORCEMENT ACTIONS")
	require.Contains(t, section, "notice of Guild A")
	require.NotContains(t, section, "notice of Guild B")

	for _, section := range []string{
		b.look(b.mod, b.modID, true, nil)[active],
		b.look(b.target, b.targetID, false, &UserProfileRequestOptions{IncludeSuspensionsEmbed: true, IncludeAllGuilds: true})[active],
	} {
		require.Contains(t, section, "notice of Guild A")
		require.Contains(t, section, "notice of Guild B")
	}
}
