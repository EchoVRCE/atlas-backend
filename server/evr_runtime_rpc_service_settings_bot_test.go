package server

import (
	"context"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

// settingsNK is a service's storage with one guild group.
type settingsNK struct {
	*occTestNakamaModule
	guild *api.Group
}

func (n *settingsNK) GroupsList(context.Context, string, string, *int, *bool, int, string) ([]*api.Group, string, error) {
	return []*api.Group{n.guild}, "", nil
}

// settingsRig is a service after its start: the settings record as the first load and the bot leave it, and the guild
// registry, which reads every guild's state under the bot's account.
type settingsRig struct {
	nk       *settingsNK
	logger   runtime.Logger
	registry *GuildGroupRegistry
	bot      string
	record   string // the record as the RPC serves it
}

func newSettingsRig(t *testing.T, bot string) *settingsRig {
	t.Helper()
	prevSettings, prevSignal := serviceSettings.Load(), serviceSettingsLoaded
	t.Cleanup(func() { serviceSettings.Store(prevSettings); serviceSettingsLoaded = prevSignal })
	serviceSettings.Store(nil)
	serviceSettingsLoaded = newSettingsLoadedSignal()

	ctx := context.Background()
	r := &settingsRig{bot: bot, logger: NewRuntimeGoLogger(zap.NewNop()), nk: &settingsNK{
		occTestNakamaModule: newOCCTestNakamaModule(),
		guild:               &api.Group{Id: uuid.Must(uuid.NewV4()).String(), Name: "guild", LangTag: GuildGroupLangTag, Metadata: `{"guild_id":"100000000000000002"}`},
	}}
	_, err := ServiceSettingsLoad(ctx, r.logger, r.nk)
	require.NoError(t, err)
	if bot != "" { // the bot's READY handler (evr_discord_appbot.go)
		settings := *ServiceSettings()
		settings.DiscordBotUserID = bot
		ServiceSettingsUpdate(&settings)
		require.NoError(t, ServiceSettingsSave(ctx, r.nk))
	}
	r.registry = &GuildGroupRegistry{ctx: ctx, logger: r.logger, nk: r.nk,
		guildGroups: atomic.NewPointer(&map[string]*GuildGroup{}), inheritanceMap: atomic.NewPointer(&map[string][]string{})}
	r.record, err = r.post("")
	require.NoError(t, err)
	return r
}

func (r *settingsRig) post(payload string) (string, error) {
	return ServiceSettingsRPC(context.Background(), r.logger, nil, r.nk, payload)
}

// stored is the settings record in the storage.
func (r *settingsRig) stored() string {
	return r.nk.objects[occStorageKey(SystemUserID, ServiceSettingsStorageCollection, ServiceSettingStorageKey)].Value
}

// guilds reads the stored record as the service does every 30 seconds, and counts the guilds that the registry's next
// rebuild finds.
func (r *settingsRig) guilds(t *testing.T) int {
	t.Helper()
	_, err := ServiceSettingsLoad(context.Background(), r.logger, r.nk)
	require.NoError(t, err)
	r.registry.rebuildGuildGroups()
	return r.registry.Length()
}

// The way to change a setting is to post the record that the RPC serves with the change in it. On a service with a bot
// that record has the user ID of the bot's account.
func TestServiceSettingsRPCTakesBackTheRecordItServes(t *testing.T) {
	r := newSettingsRig(t, uuid.Must(uuid.NewV4()).String())
	require.Contains(t, r.record, `"discord_bot_user_id": "`+r.bot+`"`)
	require.Equal(t, 1, r.guilds(t))
	answer, err := r.post(r.record)
	require.NoError(t, err)
	require.Equal(t, r.record, answer)

	flipped := strings.Replace(r.record, `"refuse_nevr_game_servers": null`, `"refuse_nevr_game_servers": false`, 1)
	require.NotEqual(t, r.record, flipped)
	answer, err = r.post(flipped)
	require.NoError(t, err)
	require.Equal(t, flipped, answer, "more than the switch has changed")
	require.Equal(t, 1, r.guilds(t))
	require.False(t, ServiceSettings().RefusesNEVRGameServers())
	require.Equal(t, r.bot, ServiceSettings().DiscordBotUserID)
}

// Without the bot's account in the record the guild registry is empty at its next rebuild, and then nobody can log in and
// no game server can register: a post cannot take it away or change it.
func TestServiceSettingsRPCKeepsTheBotsAccount(t *testing.T) {
	for name, id := range map[string]string{"emptied": "", "another account": uuid.Must(uuid.NewV4()).String(), "a Discord ID": "100000000000000003"} {
		t.Run(name, func(t *testing.T) {
			r := newSettingsRig(t, uuid.Must(uuid.NewV4()).String())
			before := r.stored()
			_, err := r.post(strings.Replace(r.record, r.bot, id, 1))
			assert.ErrorContains(t, err, "discord_bot_user_id must stay "+r.bot)
			assert.Equal(t, before, r.stored())
			assert.Equal(t, 1, r.guilds(t), "guilds in the registry")
		})
	}

	// A service whose bot has not started yet has none to keep.
	for name, id := range map[string]string{"set to an account": uuid.Must(uuid.NewV4()).String(), "set to a Discord ID": "100000000000000003"} {
		t.Run(name, func(t *testing.T) {
			r := newSettingsRig(t, "")
			_, err := r.post(strings.Replace(r.record, `"discord_bot_user_id": ""`, `"discord_bot_user_id": "`+id+`"`, 1))
			require.NoError(t, err)
			require.Equal(t, id, ServiceSettings().DiscordBotUserID)
		})
	}
	r := newSettingsRig(t, "")
	_, err := r.post(strings.Replace(r.record, `"discord_bot_user_id": ""`, `"discord_bot_user_id": "the bot"`, 1))
	require.ErrorContains(t, err, "discord_bot_user_id must be the user ID (UUID)")
}

// A switch is true or false (or null, for the one that is on when it is not set), and the poll interval 1 to 30 seconds:
// anything else is refused and the stored record stays as it was.
func TestServiceSettingsRPCRefusesWrongSwitchesAndIntervals(t *testing.T) {
	r := newSettingsRig(t, uuid.Must(uuid.NewV4()).String())
	before := r.stored()
	set := func(field, from, to string) string {
		payload := strings.Replace(r.record, `"`+field+`": `+from, `"`+field+`": `+to, 1)
		require.NotEqual(t, r.record, payload)
		return payload
	}
	for _, payload := range []string{
		set("refuse_nevr_game_servers", "null", `"false"`),
		set("refuse_nevr_game_servers", "null", `0`),
		set("require_nevr_client_update", "false", `"true"`),
		set("require_nevr_client_update", "false", `1`),
		set("queue_heartbeat_interval_seconds", "0", `31`),
		set("queue_heartbeat_interval_seconds", "0", `0.5`),
		set("queue_heartbeat_interval_seconds", "0", `-1`),
		set("queue_heartbeat_interval_seconds", "0", `"5"`),
	} {
		_, err := r.post(payload)
		assert.Error(t, err)
		assert.Equal(t, before, r.stored())
	}
	_, err := r.post(set("queue_heartbeat_interval_seconds", "0", "5"))
	require.NoError(t, err)
	require.Equal(t, 5.0, ServiceSettings().QueueHeartbeatInterval())
}
