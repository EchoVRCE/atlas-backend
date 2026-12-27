package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// noticeNK serves the bot's guilds with the settings they have in its registry.
type noticeNK struct {
	*muteBotNK
	registry *GuildGroupRegistry
}

func (n *noticeNK) GroupsGetId(_ context.Context, ids []string) ([]*api.Group, error) {
	var out []*api.Group
	for _, id := range ids {
		gg := n.registry.Get(id)
		md, err := json.Marshal(gg.GroupMetadata)
		if err != nil {
			return nil, err
		}
		out = append(out, &api.Group{Id: id, Name: gg.Name(), LangTag: GuildGroupLangTag, Metadata: string(md)})
	}
	return out, nil
}

// portal is the bot, running, with the buttons of each message its Discord got: a MessageSend cannot be read back with them.
type portal struct {
	*muteBot
	buttons []string
}

func (p *portal) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil && strings.Contains(r.URL.Path, "/channels/notice-") {
		var m map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			return nil, err
		}
		p.buttons = append(p.buttons, string(m["components"]))
		delete(m, "components")
		body, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if r.Body == nil {
		r.Body = http.NoBody
	}
	return p.muteBot.RoundTrip(r)
}

// newPortal is a portal, and enforcement/kick as a global operator calls it.
func newPortal(t *testing.T) (*portal, func(EnforcementKickRequest)) {
	b := &portal{muteBot: newMuteBot(t)}
	b.dg.Client = &http.Client{Transport: b}
	withServiceSettings(t, &ServiceSettingsData{DiscordBotUserID: newUserID()})
	previous := globalAppBot.Load()
	t.Cleanup(func() { globalAppBot.Store(previous) })
	globalAppBot.Store(b.DiscordAppBot)

	ctx := WithUserPermissions(context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, b.modID), &UserPermissions{IsGlobalOperator: true}) //nolint:staticcheck // runtime context keys are strings
	return b, func(r EnforcementKickRequest) {
		t.Helper()
		r.GroupID, r.TargetUserID = b.groupA, b.targetID
		payload, err := json.Marshal(r)
		require.NoError(t, err)
		_, err = EnforcementKickRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), nil, &noticeNK{b.nk, b.guildGroupRegistry}, string(payload))
		require.NoError(t, err)
	}
}

// What a moderator does on the web portal is logged in the guild's suspension channel, as /kick-player is.
func TestPortalEnforcementIsLoggedInTheEnforcementNoticeChannel(t *testing.T) {
	b, kick := newPortal(t)

	kick(EnforcementKickRequest{UserNotice: "appealed", SuspensionDuration: "0"})
	require.Empty(t, b.sent["notice-A"], "nothing was voided")

	kick(EnforcementKickRequest{UserNotice: "being loud", ModeratorNotes: "third time", SuspensionDuration: "2h"})
	require.Len(t, b.sent["notice-A"], 1)
	m := b.sent["notice-A"][0]
	require.NotNil(t, m.AllowedMentions)
	require.Empty(t, m.AllowedMentions.Parse, "nobody is pinged")
	require.Contains(t, b.buttons[0], `:guild-A:1002"`)
	require.Contains(t, b.buttons[0], `"enf:e:`)
	require.Contains(t, b.buttons[0], `"enf:v:`)
	e := m.Embeds[0]
	require.Contains(t, e.Title, "Suspension: ")
	require.Equal(t, "user-1001", e.Author.Name)
	require.Contains(t, e.Description, "<@!1002>")
	require.Len(t, e.Fields, 1)
	require.Equal(t, "Guild A", e.Fields[0].Name)
	for _, want := range []string{"by <@!1001>", "**2h**", "`being loud`", "third time"} {
		require.Contains(t, e.Fields[0].Value, want)
	}

	kick(EnforcementKickRequest{UserNotice: "appealed", SuspensionDuration: "0"})
	e = b.sent["notice-A"][1].Embeds[0]
	require.Equal(t, "Voided Suspension(s)", e.Title)
	require.Contains(t, e.Fields[0].Value, "voided by <@!1001>")
	require.NotContains(t, b.buttons[1], "enf:")

	kick(EnforcementKickRequest{UserNotice: "afk"})
	e = b.sent["notice-A"][2].Embeds[0]
	require.Equal(t, "Kicked Player", e.Title)
	require.Contains(t, e.Fields[0].Value, "`afk`")

	require.Empty(t, b.sent["notice-B"])
}

func TestPortalEnforcementNoticeFollowsTheGuildSettings(t *testing.T) {
	b, kick := newPortal(t)
	gg := b.guildGroupRegistry.Get(b.groupA)

	gg.RestrictEnforcerNoteVisibility = true
	kick(EnforcementKickRequest{UserNotice: "being loud", ModeratorNotes: "third time", SuspensionDuration: "2h"})
	require.NotContains(t, b.sent["notice-A"][0].Embeds[0].Fields[0].Value, "third time")

	gg.EnforcementNoticeChannelID = ""
	kick(EnforcementKickRequest{UserNotice: "being loud", SuspensionDuration: "2h"})
	require.Len(t, b.sent["notice-A"], 1)
	require.Len(t, b.sent["audit-A"], 2, "the audit channel still gets its messages")
}
