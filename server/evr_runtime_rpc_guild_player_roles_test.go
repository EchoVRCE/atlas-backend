package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
)

func guildPlayerRolesTestMap() *GuildGroupRoles {
	return &GuildGroupRoles{
		Member: "r-member", Enforcer: "r-moderator", Auditor: "r-auditor", ServerHost: "r-host",
		Allocator: "r-allocator", Suspended: "r-suspended", APIAccess: "r-api",
	}
}

func TestGuildPlayerRoles_NoSession(t *testing.T) {
	portalTestNoSession(t, "guild/player/roles", GuildPlayerRolesRPC, `{}`)
}

func TestGuildPlayerRoles(t *testing.T) {
	db, nk := portalTestNK(t)
	player, owner, staff, host, other, outsider, operator := portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db),
		portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db)
	moderator, auditor := portalTestUser(t, db), portalTestUser(t, db)
	discordID := fmt.Sprintf("%d", time.Now().UnixNano())
	portalTestExec(t, db, "UPDATE users SET custom_id = $1 WHERE id = $2", discordID, player)

	// "here": the player moderates and allocates, and is suspended. "there": the player is a plain member.
	here := portalTestGuild(t, db, &GroupMetadata{GuildID: "g-here-" + discordID, OwnerID: owner, RoleMap: *guildPlayerRolesTestMap()},
		map[string][]string{"r-member": {player, host, other}, "r-moderator": {player, moderator}, "r-auditor": {auditor}, "r-allocator": {player, staff}, "r-host": {host}, "r-suspended": {player}},
		player, owner, staff, host, other, moderator, auditor)
	there := portalTestGuild(t, db, &GroupMetadata{GuildID: "g-there-" + discordID, OwnerID: other, RoleMap: *guildPlayerRolesTestMap()},
		map[string][]string{"r-member": {player}, "r-api": {outsider}, "r-auditor": {other}}, player, other, outsider)

	want := map[string][]string{here: {"moderator", "allocator", "member"}, there: {"member"}}
	ask := fmt.Sprintf(`{"user_id":%q}`, player)
	for _, tc := range []struct {
		name, caller string
		operator     bool
		payload      string
		code         int
		guilds       []string
	}{
		{"the player, naming nobody", player, false, `{}`, 0, []string{here, there}},
		{"the player, with no body", player, false, ``, 0, []string{here, there}},
		{"the player, by their own id", player, false, ask, 0, []string{here, there}},
		{"a global operator", operator, true, ask, 0, []string{here, there}},
		{"an allocator of one guild", staff, false, ask, 0, []string{here}},
		{"a moderator of one guild", moderator, false, ask, 0, []string{here}},
		{"an auditor of one guild", auditor, false, ask, 0, []string{here}},
		{"the same by Discord ID", staff, false, fmt.Sprintf(`{"discord_id":%q}`, discordID), 0, []string{here}},
		{"the owner of one guild", owner, false, ask, 0, []string{here}},
		{"who has one guild's API access role", outsider, false, ask, 0, []string{there}},
		{"the owner of the other guild, a plain member here", other, false, ask, 0, []string{there}},
		{"a server host", host, false, ask, StatusPermissionDenied, nil},
		{"a player nobody knows", staff, false, `{"discord_id":"no such account"}`, 0, []string{}},
		{"an account nobody has", staff, false, fmt.Sprintf(`{"user_id":%q}`, uuid.Must(uuid.NewV4())), 0, []string{}},
		{"a player in none of the caller's guilds", staff, false, fmt.Sprintf(`{"user_id":%q}`, outsider), 0, []string{}},
		{"two names", staff, false, fmt.Sprintf(`{"user_id":%q,"discord_id":%q}`, player, discordID), StatusInvalidArgument, nil},
		{"an id that is none", staff, false, `{"user_id":"x"}`, StatusInvalidArgument, nil},
		{"a body that is no JSON", staff, false, `{`, StatusInvalidArgument, nil},
	} {
		out, code := portalTestCall(t, GuildPlayerRolesRPC, db, nk, tc.caller, tc.operator, tc.payload)
		if code != tc.code {
			t.Errorf("%s: code %d, want %d", tc.name, code, tc.code)
			continue
		}
		if code != 0 {
			continue
		}
		var resp GuildPlayerRolesResponse
		if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.Guilds == nil {
			t.Errorf("%s: %q, error %v", tc.name, out, err)
			continue
		}
		got := make([]string, 0, len(resp.Guilds))
		for _, g := range resp.Guilds {
			got = append(got, g.GroupID)
			if !slices.Equal(g.Roles, want[g.GroupID]) {
				t.Errorf("%s: roles %v, want %v", tc.name, g.Roles, want[g.GroupID])
			}
			if !strings.HasPrefix(g.GuildID, "g-") || g.Name != "guild "+g.GroupID {
				t.Errorf("%s: guild %+v", tc.name, g)
			}
		}
		slices.Sort(got)
		wantGuilds := slices.Clone(tc.guilds)
		slices.Sort(wantGuilds)
		if !slices.Equal(got, wantGuilds) {
			t.Errorf("%s: %d guilds, want %d", tc.name, len(got), len(wantGuilds))
		}
		// Nobody else is in the answer, and neither is the suspension.
		for _, hidden := range []string{owner, staff, host, other, operator, moderator, auditor, "suspended", "role_cache"} {
			if strings.Contains(out, hidden) {
				t.Errorf("%s: the answer holds %q", tc.name, hidden)
			}
		}
	}
}

// The answer's fields, exactly: a new one is a decision, for the web portal's proxy passes this answer whole.
func TestGuildPlayerRoles_AnswerFields(t *testing.T) {
	b, err := json.Marshal(GuildPlayerRolesResponse{Guilds: []GuildPlayerRoles{{Roles: []string{}}}})
	if err != nil || string(b) != `{"guilds":[{"group_id":"","guild_id":"","name":"","roles":[]}]}` {
		t.Errorf("%s, %v", b, err)
	}
}
