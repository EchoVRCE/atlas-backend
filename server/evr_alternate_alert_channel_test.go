package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	altAlertGuild   = "100000000000000001"
	altAlertService = "200000000000000001"
	altAlertAudit   = "200000000000000002"
	altAlertChosen  = "200000000000000003"
	altAlertForeign = "200000000000000004" // in another Discord server
	altAlertGone    = "200000000000000005"
	altAlertBroken  = "200000000000000006" // Discord fails to answer
)

// altAlertDiscord is a Discord that keeps the ids of the channels it got a message in, in order.
type altAlertDiscord struct {
	posted  []string
	lookups int
}

func (d *altAlertDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	parts := strings.Split(r.URL.Path, "/channels/")
	id, _, _ := strings.Cut(parts[len(parts)-1], "/")
	code, body := http.StatusOK, "{}"
	switch {
	case id == altAlertGone:
		code, body = http.StatusNotFound, `{"code":10003,"message":"Unknown Channel"}`
	case id == altAlertBroken:
		code = http.StatusInternalServerError
	case r.Method == http.MethodPost:
		d.posted = append(d.posted, id)
	case id == altAlertForeign:
		body = fmt.Sprintf(`{"id":%q,"guild_id":"100000000000000002"}`, id)
	default:
		body = fmt.Sprintf(`{"id":%q,"guild_id":%q}`, id, altAlertGuild)
	}
	if r.Method == http.MethodGet {
		d.lookups++
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// altAlertNK gives every account the name and Discord id that muteBotNK does.
type altAlertNK struct{ *noticeNK }

func (n *altAlertNK) AccountsGetId(ctx context.Context, ids []string) ([]*api.Account, error) {
	var out []*api.Account
	for _, id := range ids {
		a, err := n.AccountGetId(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func newAltAlertTest(t *testing.T) (*portal, *altAlertDiscord, *GuildGroup) {
	p, _ := newPortal(t)
	withServiceSettings(t, &ServiceSettingsData{DiscordBotUserID: newUserID(), ServiceAuditChannelID: altAlertService})
	d := &altAlertDiscord{}
	p.dg.Client = &http.Client{Transport: d}
	p.dg.MaxRestRetries = 0
	gg := p.guildGroupRegistry.Get(p.groupA)
	gg.GuildID, gg.AuditChannelID = altAlertGuild, altAlertAudit
	return p, d, gg
}

func TestAlternateAlertGoesToTheGuildsChannel(t *testing.T) {
	for name, tc := range map[string]struct {
		channel string
		want    []string
	}{
		"none chosen":               {"", []string{altAlertService, altAlertAudit}},
		"chosen":                    {altAlertChosen, []string{altAlertService, altAlertChosen}},
		"chosen, but deleted since": {altAlertGone, []string{altAlertService, altAlertAudit}},
	} {
		t.Run(name, func(t *testing.T) {
			p, d, gg := newAltAlertTest(t)
			gg.AlternateAlertChannelID = tc.channel
			nk := &altAlertNK{&noticeNK{p.nk, p.guildGroupRegistry}}

			history := NewLoginHistory(p.targetID)
			// The alert names the account itself from the same list as its alternates.
			history.AlternateMatches = map[string][]*AlternateSearchMatch{p.modID: {}, p.targetID: {}}
			require.NoError(t, StorableWrite(context.Background(), nk, p.targetID, history))

			h := &EventDispatcher{nk: nk, dg: p.dg, cache: &sync.Map{}, playerAuthorizations: map[string]map[string]struct{}{}}
			evt := &api.Event{Properties: map[string]string{"group_id": p.groupA, "user_id": p.targetID, "session_id": "s"}}
			require.NoError(t, h.handleLobbyAuthorized(context.Background(), NewRuntimeGoLogger(zap.NewNop()), evt))
			require.Equal(t, tc.want, d.posted)
		})
	}
}

// Only a channel of the guild's own Discord server is accepted, and only a change is checked.
func TestGuildGroupUpdateRPC_AlternateAlertChannel(t *testing.T) {
	p, d, gg := newAltAlertTest(t)
	gg.OwnerID = p.modID
	ctx := WithUserPermissions(context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, p.modID), &UserPermissions{IsGlobalOperator: true}) //nolint:staticcheck // runtime context keys are strings
	update := func(metadata string) (int, string) {
		_, err := GuildGroupUpdateRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), nil, &noticeNK{p.nk, p.guildGroupRegistry}, fmt.Sprintf(`{"group_id":%q,"metadata":%s}`, p.groupA, metadata))
		return rpcCode(t, err)
	}
	set := func(id string) string { return fmt.Sprintf(`{"alternate_alert_channel_id":%q}`, id) }

	for id, want := range map[string]string{
		altAlertForeign:              "own Discord server",
		altAlertGone:                 "can't see",
		"general":                    "must be a Discord channel ID",
		altAlertChosen + "/messages": "must be a Discord channel ID",
	} {
		code, msg := update(set(id))
		require.Equal(t, StatusInvalidArgument, code, id)
		require.Contains(t, msg, want)
	}
	code, msg := update(set(altAlertBroken))
	require.Equal(t, StatusInternalError, code)
	require.Contains(t, msg, "try again")

	// Without a database the save itself fails, which shows that the check let these through.
	saved := func(metadata string, lookups int) {
		t.Helper()
		d.lookups = 0
		_, msg := update(metadata)
		require.Equal(t, "internal error", msg)
		require.Equal(t, lookups, d.lookups)
	}
	saved(set(" "+altAlertChosen+" "), 1)
	saved(set(""), 0)
	saved(`{"block_vpn_users":true}`, 0)
	gg.AlternateAlertChannelID = altAlertGone
	saved(set(altAlertGone), 0)
	saved(`{"alternate_alert_channel_id":null}`, 0)

	previous := globalAppBot.Swap(nil)
	defer globalAppBot.Store(previous)
	_, msg = update(set(altAlertChosen))
	require.Contains(t, msg, "can't be checked right now")
}
