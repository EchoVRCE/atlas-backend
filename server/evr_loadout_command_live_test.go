package server

import (
	"context"
	"database/sql"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// fireInteraction hands the bot an interaction as Discord's gateway does; discordgo keeps the registered handlers to itself.
func fireInteraction(dg *discordgo.Session, i *discordgo.InteractionCreate) {
	field := reflect.ValueOf(dg).Elem().FieldByName("handlers")
	handlers := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().MapIndex(reflect.ValueOf("INTERACTION_CREATE"))
	for n := range handlers.Len() {
		handler := handlers.Index(n).Elem().Field(0)
		reflect.NewAt(handler.Type(), unsafe.Pointer(handler.UnsafeAddr())).Elem().Interface().(discordgo.EventHandler).Handle(dg, i)
	}
}

// A look that a player changes with a command while in the game is the look their next lobby gets, without a restart: what
// the live login holds is what lobbyAuthorize shows the others.
func TestLoadoutCommand_ACommandChangesTheRunningGame(t *testing.T) {
	const discordID, guildID = "100000000000000003", "100000000000000004"
	withServiceSettings(t, &ServiceSettingsData{})
	ctx := context.Background()
	rig := newRegistrationRig(t, zap.NewNop())
	// The tests that run right before this one leave a database server of 100 connections full for a moment: take the few
	// that are needed here first, and open no more after that.
	const connections = 10
	held := make([]*sql.Conn, 0, connections)
	rig.nk.db.SetMaxOpenConns(connections)
	rig.nk.db.SetMaxIdleConns(connections)
	require.Eventually(t, func() bool {
		if conn, err := rig.nk.db.Conn(ctx); err == nil {
			held = append(held, conn)
		}
		return len(held) == connections
	}, 30*time.Second, 2*time.Millisecond, "the database takes no more connections")
	for _, conn := range held {
		require.NoError(t, conn.Close())
	}
	player := rig.host.String()
	loginID, _ := rig.openSocket(t).logIn(t, rig.linkedHeadset(t), loginProfileJSON(pcBuild))
	live := func() AccountCosmetics { return loginParams(t, rig.loginSession(loginID)).profile.LoadoutCosmetics }
	// nextLobby is the look the others are served once the player is let into a lobby, as lobbyAuthorize makes it.
	nextLobby := func() AccountCosmetics {
		t.Helper()
		profile, err := UserServerProfileFromParameters(ctx, zap.NewNop(), rig.nk.db, rig.nk, loginParams(t, rig.loginSession(loginID)),
			rig.guild.String(), []evr.Symbol{evr.ModeArenaPublic}, evr.ModeArenaPublic)
		require.NoError(t, err)
		return AccountCosmetics{JerseyNumber: int64(profile.EquippedCosmetics.Number), Loadout: profile.EquippedCosmetics.Instances.Unified.Slots}
	}

	dg, err := discordgo.New("Bot test")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: &discordTestGateway{answers: make(chan []byte, 64)}}
	dg.State.User, dg.State.Application = &discordgo.User{ID: "100000000000000001"}, &discordgo.Application{ID: "100000000000000001"}
	ids := rig.evr.discordCache.idcache
	ids.Store(discordID, player)
	ids.Store(guildID, rig.guild.String())
	cache := &DiscordIntegrator{ctx: ctx, logger: zap.NewNop(), nk: rig.nk, db: rig.nk.db, idcache: ids,
		queueCooldowns: &MapOf[QueueEntry, time.Time]{}, queueCh: make(chan QueueEntry, 8)}
	bot := &DiscordAppBot{ctx: ctx, logger: NewRuntimeGoLogger(zap.NewNop()), nk: rig.nk, db: rig.nk.db, dg: dg, cache: cache, guildGroupRegistry: rig.guilds}
	require.NoError(t, bot.RegisterSlashCommands())
	names := GetGlobalLoadoutAutocompleteService()
	SetGlobalLoadoutAutocompleteService(NewLoadoutAutocompleteService(bot.logger, rig.nk))
	t.Cleanup(func() { SetGlobalLoadoutAutocompleteService(names) })

	command := func(name string, options ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionCreate {
		return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
			ID: "1", AppID: "1", Token: "token", Type: discordgo.InteractionApplicationCommand, GuildID: guildID,
			Member: &discordgo.Member{User: &discordgo.User{ID: discordID, Username: "a-player"}},
			Data:   discordgo.ApplicationCommandInteractionData{Name: name, Options: options},
		}}
	}
	text := func(name, value string) *discordgo.ApplicationCommandInteractionDataOption {
		return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionString, Value: value}
	}
	loadout := func(sub string, options ...*discordgo.ApplicationCommandInteractionDataOption) {
		require.NoError(t, bot.handleLoadoutCommand(ctx, dg, command("loadout", &discordgo.ApplicationCommandInteractionDataOption{
			Name: sub, Type: discordgo.ApplicationCommandOptionSubCommand, Options: options}), player))
	}
	// check that the command saved the look (which it always did), and that the running game and the next lobby have it.
	check := func(command string, has func(AccountCosmetics) bool) {
		t.Helper()
		saved, err := EVRProfileLoad(ctx, rig.nk, player)
		require.NoError(t, err)
		require.True(t, has(saved.LoadoutCosmetics), "%s: not saved: %+v", command, saved.LoadoutCosmetics)
		for end := time.Now().Add(10 * time.Second); !has(live()); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("%s: saved, and the next lobby still shows number %d and emote %s", command, nextLobby().JerseyNumber, nextLobby().Loadout.Emote)
				return
			}
		}
		if shown := nextLobby(); !has(shown) {
			t.Errorf("%s: the running game has it, and the next lobby shows number %d and emote %s", command, shown.JerseyNumber, shown.Loadout.Emote)
		}
	}

	number := &discordgo.ApplicationCommandInteractionDataOption{Name: "number", Type: discordgo.ApplicationCommandOptionInteger, Value: float64(42)}
	require.NotEqual(t, int64(42), live().JerseyNumber)
	fireInteraction(dg, command("jersey-number", number))
	check("/jersey-number", func(c AccountCosmetics) bool { return c.JerseyNumber == 42 && c.Loadout.Decal == "loadout_number" })

	emote := "" // one that everybody owns
	for item, owned := range cosmeticDefaults(false)["arena"] {
		if owned && strings.HasPrefix(item, "emote_") && item != live().Loadout.Emote && item != "emote_kissy_lips_a" && (emote == "" || item < emote) {
			emote = item
		}
	}
	require.NotEmpty(t, emote)
	loadout("store", text("name", "one"))
	loadout("set", text("slot", "emote"), text("value", emote))
	check("/loadout set", func(c AccountCosmetics) bool { return c.Loadout.Emote == emote })
	loadout("get", text("name", "one"))
	check("/loadout get", func(c AccountCosmetics) bool { return c.JerseyNumber == 42 && c.Loadout.Emote != emote })
}
