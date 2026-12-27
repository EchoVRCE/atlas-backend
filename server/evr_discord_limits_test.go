package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// serversInTowns are n free game servers, each on a host of its own in a town of its own.
func serversInTowns(n int) []*MatchLabel {
	labels := make([]*MatchLabel, 0, n)
	for i := range n {
		labels = append(labels, &MatchLabel{
			ID: MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "node"}, LobbyType: UnassignedLobby, Mode: evr.ModeUnloaded, Level: evr.LevelUnloaded,
			GameServer: &GameServerPresence{
				ServerID: uint64(i + 1), City: fmt.Sprintf("Town %c%c", 'A'+i/26, 'A'+i%26), CountryCode: "US", RegionCodes: []string{"default", "us-east"},
				Endpoint: evr.Endpoint{InternalIP: net.IPv4(10, 0, 0, 1), ExternalIP: net.IPv4(198, 51, byte(100+i/200), byte(1+i%200)), Port: 6792},
			},
		})
	}
	return labels
}

func matchesOf(labels []*MatchLabel) []*api.Match {
	matches := make([]*api.Match, 0, len(labels))
	for _, label := range labels {
		matches = append(matches, &api.Match{MatchId: label.ID.String(), Label: wrapperspb.String(label.GetLabel())})
	}
	return matches
}

// Discord refuses an answer with more than 25 choices, and whoever types then sees no choice at all.
func TestAutocompletesFitWhatDiscordTakes(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	g := newDiscordTestGateway(t, &discordTestNK{occTestNakamaModule: newOCCTestNakamaModule(), botID: uuid.Must(uuid.NewV4()).String(), matches: matchesOf(serversInTowns(40))})
	g.bot.cache.idcache.Store("300", uuid.Must(uuid.NewV4()).String()) // the guild
	g.bot.cache.idcache.Store("500", uuid.Must(uuid.NewV4()).String()) // who types

	choices := func(command, typed string) []string {
		t.Helper()
		g.events <- fmt.Sprintf(`{"op":0,"s":2,"t":"INTERACTION_CREATE","d":{"id":"1","application_id":"2","type":4,"token":"t","version":1,
			"guild_id":"300","channel_id":"400","member":{"user":{"id":"500","username":"u"}},
			"data":{"id":"9","name":%q,"type":1,"options":[{"name":"region","type":3,"value":%q,"focused":true}]}}}`, command, typed)
		var answer struct {
			Data struct {
				Choices []struct {
					Name string `json:"name"`
				} `json:"choices"`
			} `json:"data"`
		}
		select {
		case body := <-g.answers:
			require.NoError(t, json.Unmarshal(body, &answer))
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no answer", command)
		}
		names := make([]string, 0, len(answer.Data.Choices))
		for _, choice := range answer.Data.Choices {
			names = append(names, choice.Name)
		}
		return names
	}
	for _, command := range []string{"create", "show", "blacklist-server"} {
		assert.Len(t, choices(command, ""), 25, command)
		// The one that is typed comes up wherever it is in the whole list.
		last := choices(command, "town bn")
		if assert.Len(t, last, 1, command) {
			assert.Contains(t, last[0], "Town BN", command)
		}
	}
	assert.Equal(t, "all", choices("show", "")[0])
	assert.Equal(t, []string{"Town AA", "Town AB"}, func() []string {
		names := choices("create", "")
		return []string{names[0][:len("Town AA")], names[1][:len("Town AB")]}
	}(), "the first of the list as it was sorted")
}

// The status message of a region with a hundred servers, or five hundred, is one that Discord takes: at most 25 fields and
// 6,000 characters. The last field says how many servers are left out.
func TestRegionStatusFitsWhatDiscordTakes(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	status := func(labels []*MatchLabel) *discordgo.MessageEmbed {
		t.Helper()
		g := &discordTestGateway{answers: make(chan []byte, 1)}
		dg, err := discordgo.New("Bot test")
		require.NoError(t, err)
		dg.Client = &http.Client{Transport: g}
		bot := &DiscordAppBot{dg: dg, nk: &discordTestNK{occTestNakamaModule: newOCCTestNakamaModule(), matches: matchesOf(labels)}}
		require.NoError(t, bot.createRegionStatusEmbed(context.Background(), NewRuntimeGoLogger(zap.NewNop()), "us-east", "400", &discordgo.Message{ID: "1000000000000000000"}))
		var edit struct {
			Embeds []*discordgo.MessageEmbed `json:"embeds"`
		}
		require.NoError(t, json.Unmarshal(<-g.answers, &edit))
		require.Len(t, edit.Embeds, 1)
		return edit.Embeds[0]
	}

	for servers, last := range map[int]string{3: "Unassigned", 25: "Unassigned", 26: "and 2 more", 100: "and 76 more", 500: "and 476 more"} {
		fields := status(serversInTowns(servers)).Fields
		assert.Len(t, fields, min(servers, 25), "%d servers", servers)
		assert.Equal(t, "1", fields[0].Name)
		assert.Equal(t, last, fields[len(fields)-1].Value, "%d servers", servers)
	}

	// Twenty full lobbies whose players have long names: few enough fields, too many characters.
	busy := serversInTowns(20)
	for _, label := range busy {
		label.Mode, label.LobbyType, label.Size = evr.ModeSocialPublic, PublicLobby, 12
		for range label.Size {
			label.Players = append(label.Players, PlayerInfo{DisplayName: strings.Repeat("d", 24), Username: strings.Repeat("u", 24)})
		}
	}
	embed := status(busy)
	length := len(embed.Title) + len(embed.Description) + len(embed.Footer.Text)
	for _, field := range embed.Fields {
		length += len(field.Name) + len(field.Value)
	}
	assert.LessOrEqual(t, length, 6000)
	shown := len(embed.Fields) - 1
	assert.Positive(t, shown)
	assert.Equal(t, fmt.Sprintf("and %d more", len(busy)-shown), embed.Fields[shown].Value)
}
