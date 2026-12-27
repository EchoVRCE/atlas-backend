package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestGetClientRoleRPC_AuditorGuilds(t *testing.T) {
	db, nk := portalTestNK(t)
	user, owner, plain := portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db)

	md := func(negated ...string) *GroupMetadata {
		return &GroupMetadata{GuildID: "1", OwnerID: owner, NegatedEnforcerIDs: negated,
			RoleMap: GuildGroupRoles{Enforcer: "role-enforcer", Auditor: "role-auditor", Allocator: "role-allocator"}}
	}
	audits := portalTestGuild(t, db, md(), map[string][]string{"role-auditor": {user}}, user, owner, plain)
	enforces := portalTestGuild(t, db, md(), map[string][]string{"role-enforcer": {user}}, user, owner)
	portalTestGuild(t, db, md(user), map[string][]string{"role-auditor": {user}}, user, owner) // the role is taken back

	ids := func(guilds []GuildInfo) []string {
		out := make([]string, 0, len(guilds))
		for _, g := range guilds {
			out = append(out, g.ID)
		}
		slices.Sort(out)
		return out
	}
	out, code := portalTestCall(t, GetClientRoleRPC, db, nk, user, false, "{}")
	if code != 0 {
		t.Fatalf("refused with code %d", code)
	}
	var resp ClientRoleResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if got := ids(resp.AuditorGuilds); !slices.Equal(got, []string{audits}) {
		t.Errorf("auditor_guilds = %v, want %s", got, audits)
	}
	if got := ids(resp.ModeratorGuilds); !slices.Equal(got, []string{enforces}) {
		t.Errorf("moderator_guilds = %v, want %s as before", got, enforces)
	}
	if len(resp.AllocatorGuilds) != 0 {
		t.Errorf("allocator_guilds = %v, want none as before", resp.AllocatorGuilds)
	}

	out, _ = portalTestCall(t, GetClientRoleRPC, db, nk, plain, false, "{}")
	if !strings.Contains(out, `"auditor_guilds":[]`) {
		t.Errorf("a player with no role: %s, want an empty auditor_guilds", out)
	}
}

func TestGetClientRoleRPC_NoSessionRefused(t *testing.T) {
	portalTestNoSession(t, "get_client_role", GetClientRoleRPC, "{}")
}
