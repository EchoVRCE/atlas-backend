package server

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// From upstream's tests of the same name: the parts that need no enforcement. Those of guild/group/update run on the
// test database here.

const (
	inhSrc   = "group-src"   // the guild inherited from
	inhOther = "group-other" // another one
)

func TestSuspensionInheritanceFilter_Validate(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    SuspensionInheritanceFilter
		ok   bool
	}{
		{"zero", SuspensionInheritanceFilter{}, true},
		{"full bans and a week", SuspensionInheritanceFilter{Scope: InheritScopeFullBans, MinimumDurationSeconds: 604800}, true},
		{"negative minimum", SuspensionInheritanceFilter{MinimumDurationSeconds: -1}, false},
		{"minimum that would overflow a Duration", SuspensionInheritanceFilter{MinimumDurationSeconds: 1 << 62}, false},
		{"unknown scope", SuspensionInheritanceFilter{Scope: "everything"}, false},
		{"rules", SuspensionInheritanceFilter{Default: InheritDefaultExclude, IncludeRules: []SuspensionInheritanceRule{{"tier", "high"}}}, true},
		{"unknown default", SuspensionInheritanceFilter{Default: "maybe"}, false},
		{"rule without a key", SuspensionInheritanceFilter{ExcludeRules: []SuspensionInheritanceRule{{"", "high"}}}, false},
		{"rule twice", SuspensionInheritanceFilter{ExcludeRules: []SuspensionInheritanceRule{{"tier", "high"}, {"tier", "high"}}}, false},
		{"rule in both lists", SuspensionInheritanceFilter{ExcludeRules: []SuspensionInheritanceRule{{"tier", "high"}}, IncludeRules: []SuspensionInheritanceRule{{"tier", "high"}}}, false},
		{"rule too long", SuspensionInheritanceFilter{IncludeRules: []SuspensionInheritanceRule{{"tier", strings.Repeat("x", maxStringPropertyBytes+1)}}}, false},
		{"too many rules", SuspensionInheritanceFilter{IncludeRules: manyInheritanceRules(maxInheritanceRulesList + 1)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.f.Validate(); (err == nil) != tc.ok {
				t.Fatalf("Validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func manyInheritanceRules(n int) []SuspensionInheritanceRule {
	rules := make([]SuspensionInheritanceRule, 0, n)
	for i := range n {
		rules = append(rules, SuspensionInheritanceRule{Key: "k", Value: fmt.Sprint(i)})
	}
	return rules
}

func TestGroupMetadata_ValidateSuspensionInheritanceFilters(t *testing.T) {
	md := &GroupMetadata{
		SuspensionInheritanceGroupIDs: []string{inhSrc},
		SuspensionInheritanceFilters:  map[string]SuspensionInheritanceFilter{inhSrc: {Scope: InheritScopeFullBans}},
	}
	if err := md.ValidateSuspensionInheritanceFilters(); err != nil {
		t.Fatalf("valid filter rejected: %v", err)
	}

	md.SuspensionInheritanceFilters = map[string]SuspensionInheritanceFilter{"not-a-link": {Scope: InheritScopeFullBans}}
	if err := md.ValidateSuspensionInheritanceFilters(); err == nil {
		t.Fatal("a filter for a source the guild does not inherit from must be rejected")
	}

	md.SuspensionInheritanceFilters = map[string]SuspensionInheritanceFilter{inhSrc: {Scope: "bogus"}}
	if err := md.ValidateSuspensionInheritanceFilters(); err == nil {
		t.Fatal("an invalid filter must be rejected")
	}
}

// inhGuild is a guild that inherits from inhSrc with a filter, and its owner.
func inhGuild(t *testing.T) (call func(fn rpcFunction, payload string) (string, int), groupID string, stored func() (name, metadata string), load func() *GuildGroup) {
	t.Helper()
	db, nk := portalTestNK(t)
	owner := portalTestUser(t, db)
	groupID = portalTestGuild(t, db, &GroupMetadata{
		GuildID: "1", OwnerID: owner,
		SuspensionInheritanceGroupIDs: []string{inhSrc},
		SuspensionInheritanceFilters:  map[string]SuspensionInheritanceFilter{inhSrc: {MinimumDurationSeconds: 604800, Scope: InheritScopeFullBans}},
	}, nil, owner)
	call = func(fn rpcFunction, payload string) (string, int) {
		return portalTestCall(t, fn, db, nk, owner, false, payload)
	}
	stored = func() (name, metadata string) {
		if err := db.QueryRow("SELECT name, metadata FROM groups WHERE id = $1", groupID).Scan(&name, &metadata); err != nil {
			t.Fatal(err)
		}
		return name, metadata
	}
	load = func() *GuildGroup {
		gg, err := GuildGroupLoad(context.Background(), nk, groupID)
		if err != nil {
			t.Fatal(err)
		}
		return gg
	}
	return call, groupID, stored, load
}

// A request that could not have been meant is refused before anything is written.
func TestGuildGroupUpdateRPC_RejectsInvalidFilterWithoutWriting(t *testing.T) {
	call, gid, stored, _ := inhGuild(t)
	name, metadata := stored()
	for what, md := range map[string]string{
		"unknown scope":            `{"suspension_inheritence_group_ids":["` + inhSrc + `"],"suspension_inheritance_filters":{"` + inhSrc + `":{"scope":"bogus"}}}`,
		"negative minimum":         `{"suspension_inheritence_group_ids":["` + inhSrc + `"],"suspension_inheritance_filters":{"` + inhSrc + `":{"minimum_duration_seconds":-5}}}`,
		"filter without a link":    `{"suspension_inheritence_group_ids":[],"suspension_inheritance_filters":{"` + inhSrc + `":{"scope":"full_bans"}}}`,
		"filter on the wrong link": `{"suspension_inheritence_group_ids":["` + inhOther + `"],"suspension_inheritance_filters":{"` + inhSrc + `":{"scope":"full_bans"}}}`,
	} {
		if _, code := call(GuildGroupUpdateRPC, `{"group_id":"`+gid+`","name":"renamed `+gid+`","metadata":`+md+`}`); code != StatusInvalidArgument {
			t.Errorf("%s: code %d, want %d", what, code, StatusInvalidArgument)
		}
		if n, m := stored(); n != name || m != metadata {
			t.Errorf("%s: a refused request wrote: name %q, metadata %s", what, n, m)
		}
	}
}

// A client that saves without the key keeps the filters whose source is still
// linked, and one that sends the key, even empty or null, replaces them.
func TestGuildGroupUpdateRPC_InheritanceFiltersOmittedKeptEmptyCleared(t *testing.T) {
	link := `"suspension_inheritence_group_ids":["` + inhSrc + `"]`
	full := map[string]SuspensionInheritanceFilter{inhSrc: {MinimumDurationSeconds: 86400, Scope: InheritScopeAll, Default: InheritDefaultExclude,
		ExcludeRules: []SuspensionInheritanceRule{{"tier", "low"}}, IncludeRules: []SuspensionInheritanceRule{{"permanent", "true"}}}}
	fullJSON, _ := json.Marshal(full)
	for _, c := range []struct {
		name, metadata string
		want           map[string]SuspensionInheritanceFilter
	}{
		{"omitted keeps", `{` + link + `,"minimum_discord_account_age_days":5}`, map[string]SuspensionInheritanceFilter{inhSrc: {MinimumDurationSeconds: 604800, Scope: InheritScopeFullBans}}},
		{"empty object clears", `{` + link + `,"suspension_inheritance_filters":{}}`, nil},
		{"null clears", `{` + link + `,"suspension_inheritance_filters":null}`, nil},
		{"replaced, every field", `{` + link + `,"suspension_inheritance_filters":` + string(fullJSON) + `}`, full},
		{"omitted, the link too, keeps both", `{"minimum_discord_account_age_days":5}`, map[string]SuspensionInheritanceFilter{inhSrc: {MinimumDurationSeconds: 604800, Scope: InheritScopeFullBans}}},
		{"omitted with the link dropped drops the filter", `{"suspension_inheritence_group_ids":[]}`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			call, gid, _, load := inhGuild(t)
			out, code := call(GuildGroupUpdateRPC, `{"group_id":"`+gid+`","metadata":`+c.metadata+`}`)
			if code != 0 {
				t.Fatalf("refused with code %d", code)
			}
			if got := load().SuspensionInheritanceFilters; !reflect.DeepEqual(got, c.want) {
				t.Errorf("filters after the save = %+v, want %+v", got, c.want)
			}
			// The answer is what the page shows next: the filters beside the guild's other settings.
			var resp struct {
				GuildGroup struct {
					Filters map[string]SuspensionInheritanceFilter `json:"suspension_inheritance_filters"`
				} `json:"guild_group"`
			}
			if err := json.Unmarshal([]byte(out), &resp); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(resp.GuildGroup.Filters, c.want) {
				t.Errorf("filters in the answer = %+v, want %+v", resp.GuildGroup.Filters, c.want)
			}
		})
	}
}

// Saving something else of the guild keeps the filters.
func TestGuildGroupRolesUpdateRPC_KeepsInheritanceFilters(t *testing.T) {
	call, gid, _, load := inhGuild(t)
	before := load().SuspensionInheritanceFilters
	roles, _ := json.Marshal(GuildGroupRoles{Enforcer: "role-1"})
	if _, code := call(GuildGroupRolesUpdateRPC, `{"group_id":"`+gid+`","roles":`+string(roles)+`}`); code != 0 {
		t.Fatalf("refused with code %d", code)
	}
	if gg := load(); len(before) != 1 || !reflect.DeepEqual(gg.SuspensionInheritanceFilters, before) || gg.RoleMap.Enforcer != "role-1" {
		t.Errorf("after the roles were saved: filters %+v, enforcer role %q", gg.SuspensionInheritanceFilters, gg.RoleMap.Enforcer)
	}
}
