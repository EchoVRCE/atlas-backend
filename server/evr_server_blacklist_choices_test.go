package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// operatorsNK knows the operators of the game servers.
type operatorsNK struct {
	runtime.NakamaModule
	names map[string]string
}

func (n *operatorsNK) UsersGetId(_ context.Context, userIDs, _ []string) ([]*api.User, error) {
	users := make([]*api.User, 0, len(userIDs))
	for _, id := range userIDs {
		if name, ok := n.names[id]; ok {
			users = append(users, &api.User{Id: id, Username: name})
		}
	}
	return users, nil
}

// blacklistRig is a bot in one guild, whose game servers a player picks from. No
// answer of the bot may have an address of theirs.
type blacklistRig struct {
	*discordTestGateway
	nk      *occTestNakamaModule
	player  string
	servers []*MatchLabel
}

func newBlacklistRig(t *testing.T, operators map[string]string, servers ...*MatchLabel) *blacklistRig {
	t.Helper()
	withServiceSettings(t, &ServiceSettingsData{})
	r := &blacklistRig{nk: newOCCTestNakamaModule(), player: uuid.Must(uuid.NewV4()).String(), servers: servers}
	r.nk.NakamaModule = &operatorsNK{names: operators}
	r.discordTestGateway = newDiscordTestGateway(t, &discordTestNK{occTestNakamaModule: r.nk, botID: uuid.Must(uuid.NewV4()).String(), matches: matchesOf(servers)})
	r.bot.db = openStubMembershipDB(t, false)
	r.bot.cache.idcache.Store("300", uuid.Must(uuid.NewV4()).String()) // the guild
	r.bot.cache.idcache.Store("500", r.player)
	return r
}

func blacklistTestServer(n byte, presence GameServerPresence) *MatchLabel {
	presence.RegionCodes = []string{"default"}
	presence.Endpoint = evr.Endpoint{InternalIP: net.IPv4(10, 0, 0, n), ExternalIP: net.IPv4(203, 0, 113, n), Port: 6792}
	presence.EndpointID = EncodeEndpointID(presence.Endpoint.ExternalIP.String())
	return &MatchLabel{ID: MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "node"}, LobbyType: UnassignedLobby, Mode: evr.ModeUnloaded, GameServer: &presence}
}

func (r *blacklistRig) send(kind int, command, value string) {
	r.events <- fmt.Sprintf(`{"op":0,"s":2,"t":"INTERACTION_CREATE","d":{"id":"1","application_id":"2","type":%d,"token":"t","version":1,
		"guild_id":"300","channel_id":"400","member":{"user":{"id":"500","username":"u"}},
		"data":{"id":"9","name":%q,"type":1,"options":[{"name":"server","type":3,"value":%q,"focused":true}]}}}`, kind, command, value)
}

func (r *blacklistRig) answer(t *testing.T) []byte {
	t.Helper()
	select {
	case body := <-r.answers:
		for _, label := range r.servers {
			require.NotContains(t, string(body), label.GameServer.Endpoint.GetExternalIP())
			require.NotContains(t, string(body), label.GameServer.Endpoint.InternalIP.String())
			require.NotContains(t, string(body), label.GameServer.EndpointID)
		}
		return body
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
		return nil
	}
}

// choices are the choices of a command's list when typed is typed.
func (r *blacklistRig) choices(t *testing.T, command, typed string) []*discordgo.ApplicationCommandOptionChoice {
	t.Helper()
	r.send(4, command, typed)
	var list struct {
		Data struct {
			Choices []*discordgo.ApplicationCommandOptionChoice `json:"choices"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(r.answer(t), &list))
	for _, choice := range list.Data.Choices {
		require.LessOrEqual(t, len(choice.Name), 100, "what Discord takes")
	}
	return list.Data.Choices
}

// run is what the bot says to a command with a choice.
func (r *blacklistRig) run(t *testing.T, command string, choice any) string {
	t.Helper()
	r.send(2, command, choice.(string))
	for {
		var edit struct {
			Content string `json:"content"`
		}
		require.NoError(t, json.Unmarshal(r.answer(t), &edit))
		if edit.Content != "" {
			return edit.Content
		}
	}
}

func (r *blacklistRig) blacklisted() map[string]struct{} {
	return loadUserBlacklist(context.Background(), r.nk, r.player).IPSet()
}

// A player blacklists a server and takes it off again, picking it from the lists
// that Discord shows: by location, region and operator, at no step by its address.
func TestServerBlacklistCommands_ShowNoAddress(t *testing.T) {
	operator := uuid.Must(uuid.NewV4())
	r := newBlacklistRig(t, map[string]string{operator.String(): "test-operator"},
		blacklistTestServer(11, GameServerPresence{OperatorID: operator, City: "Testville", Region: "Testshire", CountryCode: "ZZ", DefaultRegion: "zz-test"}),
		blacklistTestServer(12, GameServerPresence{}), // nothing is known of it but its address
		blacklistTestServer(13, GameServerPresence{City: strings.Repeat("Long", 40), CountryCode: "ZZ"}),
	)
	history := NewLatencyHistory()
	history.Add(net.IPv4(203, 0, 113, 11), 40, 10, time.Now().Add(-time.Hour))
	stored, err := json.Marshal(history)
	require.NoError(t, err)
	r.nk.seedObject(r.player, LatencyHistoryStorageCollection, LatencyHistoryStorageKey, string(stored))

	list := r.choices(t, "blacklist-server", "")
	require.Len(t, list, len(r.servers))
	require.Equal(t, "Testville, Testshire, ZZ (zz-test) [test-operator] -- 40ms", list[0].Name)
	values := map[string]any{}
	for _, choice := range list {
		values[choice.Name] = choice.Value
	}
	require.Contains(t, values, "Unknown location")
	require.Len(t, r.choices(t, "blacklist-server", "test-operator"), 1)

	// The value is mapped back to the address, which is what matchmaking compares.
	require.Contains(t, r.run(t, "blacklist-server", list[0].Value), "`Testville, Testshire, ZZ (zz-test) [test-operator]` has been added")
	require.Equal(t, map[string]struct{}{"203.0.113.11": {}}, r.blacklisted())
	require.Contains(t, r.run(t, "blacklist-server", list[0].Value), "already blacklisted")
	require.Contains(t, r.run(t, "blacklist-server", values["Unknown location"]), "`Unknown location` has been added")
	require.Equal(t, map[string]struct{}{"203.0.113.11": {}, "203.0.113.12": {}}, r.blacklisted())

	// Nothing that is not in the list is taken.
	require.Contains(t, r.run(t, "blacklist-server", "something else"), "not found")
	require.Len(t, r.blacklisted(), 2)

	list = r.choices(t, "blacklist-server-remove", "testville")
	require.Len(t, list, 1)
	require.Contains(t, r.run(t, "blacklist-server-remove", list[0].Value), "has been removed")
	require.Equal(t, map[string]struct{}{"203.0.113.12": {}}, r.blacklisted())
}

// Two servers of one operator in one town have the same name but for a mark, which is the same in both lists.
func TestServerBlacklistCommands_TellAlikeServersApart(t *testing.T) {
	operator := uuid.Must(uuid.NewV4())
	alike := GameServerPresence{OperatorID: operator, City: strings.Repeat("Testville ", 12), CountryCode: "ZZ"} // the longest name there is
	r := newBlacklistRig(t, map[string]string{operator.String(): "test-operator"}, blacklistTestServer(11, alike), blacklistTestServer(12, alike))

	names := func(command string) map[any]string {
		t.Helper()
		list := r.choices(t, command, "")
		require.Len(t, list, 2, command)
		require.NotEqual(t, list[0].Name, list[1].Name, command)
		require.NotEqual(t, list[0].Value, list[1].Value, command)
		return map[any]string{list[0].Value: list[0].Name, list[1].Value: list[1].Name}
	}
	offered := names("blacklist-server")
	for value, name := range offered {
		require.Contains(t, r.run(t, "blacklist-server", value), "`"+name+"` has been added")
	}
	require.Equal(t, offered, names("blacklist-server-remove"))
	require.Len(t, r.blacklisted(), 2)
	for value, name := range offered {
		require.Contains(t, r.run(t, "blacklist-server-remove", value), "`"+name+"` has been removed")
		break
	}

	// The one that is left has no other to be told from, and the mark was not stored.
	list := r.choices(t, "blacklist-server-remove", "")
	require.Len(t, list, 1)
	require.NotContains(t, list[0].Name, "#")
}

// The lists name a server's town. What they submit is not the id that server/scores has for it.
func TestServerBlacklistChoice_IsNotTheScoresID(t *testing.T) {
	r := newBlacklistRig(t, nil, blacklistTestServer(11, GameServerPresence{City: "Testville", CountryCode: "ZZ"}))
	list := r.choices(t, "blacklist-server", "")
	require.Len(t, list, 1)
	require.NotEqual(t, SaltedEndpointID(serverScoresPurpose, "203.0.113.11"), list[0].Value)
	require.Equal(t, list[0].Value, r.choices(t, "blacklist-server", "")[0].Value)
}

// A list that was stored before has the address for the name of a server without a location.
func TestServerBlacklistRemove_OldEntryShowsNoAddress(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	player := uuid.Must(uuid.NewV4()).String()
	occ := newOCCTestNakamaModule()
	occ.seedObject(player, ServerBlacklistStorageCollection, ServerBlacklistStorageKey, `{"servers":{"203.0.113.21":"203.0.113.21","203.0.113.22":"Testville, ZZ"}}`)
	g := newDiscordTestGateway(t, &discordTestNK{occTestNakamaModule: occ, botID: uuid.Must(uuid.NewV4()).String()})
	g.bot.cache.idcache.Store("300", uuid.Must(uuid.NewV4()).String())
	g.bot.cache.idcache.Store("500", player)

	g.events <- `{"op":0,"s":2,"t":"INTERACTION_CREATE","d":{"id":"1","application_id":"2","type":4,"token":"t","version":1,
		"guild_id":"300","channel_id":"400","member":{"user":{"id":"500","username":"u"}},
		"data":{"id":"9","name":"blacklist-server-remove","type":1,"options":[{"name":"server","type":3,"value":"","focused":true}]}}}`
	select {
	case body := <-g.answers:
		require.NotContains(t, string(body), "203.0.113.")
		require.Contains(t, string(body), "Testville, ZZ")
		require.Contains(t, string(body), "Unknown location")
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
	}
}
