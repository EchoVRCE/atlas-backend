package server

import (
	"encoding/json"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"
)

// serverLocationJSONKeys are the keys of a label's game server that say where it
// is, closer than its city.
var serverLocationJSONKeys = []string{"endpoint", "endpoint_id", "geohash", "latitude", "longitude", "asn"}

// GET /v2/match shows guild staff and a server's host the full label. Of where the
// server is, they see what a plain member sees: city, region and country.
func TestFilterMatchForUser_NoServerLocationWithoutPrivateDataAccess(t *testing.T) {
	label := newLocationTestLabel(t)
	label.GameServer.EndpointID = EncodeEndpointID(testLocServerIP)
	match := (&locationLabelNK{label: label}).match(t)
	groupID := label.GroupID.String()
	staff := uuid.Must(uuid.NewV4()).String()
	guild := func(roles GuildGroupRoles) map[string]*GuildGroup {
		return map[string]*GuildGroup{groupID: {
			Group:         &api.Group{Id: groupID},
			GroupMetadata: GroupMetadata{RoleMap: roles},
			State:         &GuildGroupState{RoleCache: map[string]map[string]bool{"role": {staff: true}}},
		}}
	}
	server := func(userID string, operator, access bool, guilds map[string]*GuildGroup) (string, map[string]any) {
		t.Helper()
		got := filterMatchForUser(match, userID, operator, access, guilds, map[string]bool{}, map[string]bool{groupID: true})
		require.NotNil(t, got)
		shown := struct {
			GameServer map[string]any `json:"broadcaster"`
		}{}
		require.NoError(t, json.Unmarshal([]byte(got.GetLabel().GetValue()), &shown))
		require.NotNil(t, shown.GameServer, "not the full label")
		return got.GetLabel().GetValue(), shown.GameServer
	}

	plain := filterMatchForUser(match, staff, false, false, nil, map[string]bool{}, map[string]bool{groupID: true})
	require.NotNil(t, plain)
	member := PublicMatchLabel{}
	require.NoError(t, json.Unmarshal([]byte(plain.GetLabel().GetValue()), &member))
	require.Equal(t, testLocServerCity, member.ServerCity)

	host := label.GameServer.OperatorID.String()
	callers := map[string]struct {
		userID string
		guilds map[string]*GuildGroup
	}{
		"host":     {host, nil},
		"auditor":  {staff, guild(GuildGroupRoles{Auditor: "role"})},
		"enforcer": {staff, guild(GuildGroupRoles{Enforcer: "role"})},
	}
	for name, caller := range callers {
		text, shown := server(caller.userID, false, false, caller.guilds)
		for _, key := range serverLocationJSONKeys {
			require.Empty(t, shown[key], "%s: %s", name, key)
		}
		for _, value := range []string{testLocServerIP, "10.0.0.9", label.GameServer.EndpointID, testLocServerGeoHash} {
			require.NotContains(t, text, value, name)
		}
		require.Equal(t, member.ServerCity, shown["city"], name)
		require.Equal(t, member.ServerRegion, shown["default_region"], name)
		require.Equal(t, member.ServerCountry, shown["country_code"], name)
		require.Equal(t, testLocServerRegion, shown["region"], name)

		// With the access, all but the endpoint, which this listing shows to global operators only.
		_, shown = server(caller.userID, false, true, caller.guilds)
		for _, key := range serverLocationJSONKeys {
			if key != "endpoint" {
				require.NotEmpty(t, shown[key], "%s with the access: %s", name, key)
			}
		}
	}
	_, shown := server(staff, true, false, nil)
	for _, key := range serverLocationJSONKeys {
		require.NotEmpty(t, shown[key], "operator: %s", key)
	}

	// The label that was redacted is not changed.
	require.Zero(t, label.RedactServerLocation().GameServer.Latitude)
	require.Equal(t, testLocServerGeoHash, label.GameServer.GeoHash)
	require.NotZero(t, label.GameServer.Latitude)
	require.Nil(t, (*MatchLabel)(nil).RedactServerLocation())
	require.Nil(t, (&MatchLabel{}).RedactServerLocation().GameServer)
}
