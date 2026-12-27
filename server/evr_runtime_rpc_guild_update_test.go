package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

// guildUpdateTest is a guild with settings of every kind, its owner, and the calls the tests make on it.
type guildUpdateTest struct {
	stored func() string // the metadata as it is stored
	want   func(change func(*GroupMetadata)) string
	update func(metadata string) (string, int)
}

func newGuildUpdateTest(t *testing.T, settle ...func(*GroupMetadata)) *guildUpdateTest {
	t.Helper()
	db, nk := portalTestNK(t)
	owner := portalTestUser(t, db)
	allow := true
	settings := func() *GroupMetadata {
		md := &GroupMetadata{
			OwnerID:                       owner,
			GuildID:                       "guild-of-" + owner,
			MinimumDiscordAccountAgeDays:  7,
			RoleMap:                       GuildGroupRoles{Enforcer: "enforcers", Member: "members"},
			MatchmakingChannelIDs:         map[string]string{"arena": "1", "combat": "2"},
			AuditChannelID:                "audit",
			BlockVPNUsers:                 true,
			FraudScoreThreshold:           80,
			AllowedFeatures:               []string{"a", "b"},
			NegatedEnforcerIDs:            []string{owner},
			CreateCommandMaxPlayersByMode: map[string]int{"echo_arena": 8, "echo_combat": 8},
			KickPlayerAllowPrivates:       &allow,
			LoadoutCommandUsernames:       []string{"one"},
			LoadoutCommandDiscordIDs:      []string{"100000000000000001"},
			SuspensionDMFooter:            "footer",
		}
		for _, change := range settle {
			change(md)
		}
		return md
	}
	groupID := portalTestGuild(t, db, settings(), nil, owner)
	asJSON := func(md *GroupMetadata) string {
		b, err := json.Marshal(md)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return &guildUpdateTest{
		stored: func() string {
			md, err := GroupMetadataLoad(context.Background(), db, groupID)
			if err != nil {
				t.Fatal(err)
			}
			return asJSON(md)
		},
		want: func(change func(*GroupMetadata)) string {
			md := settings()
			change(md)
			return asJSON(md)
		},
		update: func(metadata string) (string, int) {
			return portalTestCall(t, GuildGroupUpdateRPC, db, nk, owner, false, fmt.Sprintf(`{"group_id":%q,"metadata":%s}`, groupID, metadata))
		},
	}
}

func TestGuildGroupUpdateRPC_KeepsWhatTheRequestDoesNotName(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		change         func(*GroupMetadata)
	}{
		{"nothing named", `{}`, func(*GroupMetadata) {}},
		{"one setting", `{"fraud_score_threshold":50}`, func(md *GroupMetadata) { md.FraudScoreThreshold = 50 }},
		{"cleared with empty values", `{"loadout_command_usernames":[],"matchmaking_channel_ids":{},"suspension_dm_footer":"","block_vpn_users":false,"minimum_discord_account_age_days":0}`,
			func(md *GroupMetadata) {
				md.LoadoutCommandUsernames, md.MatchmakingChannelIDs, md.SuspensionDMFooter = []string{}, map[string]string{}, ""
				md.BlockVPNUsers, md.MinimumDiscordAccountAgeDays = false, 0
			}},
		{"cleared with null", `{"loadout_command_user_ids":null,"roles":null,"fraud_score_threshold":null,"kick_player_allow_privates":null,"audit_channel_id":null}`,
			func(md *GroupMetadata) {
				md.LoadoutCommandDiscordIDs, md.RoleMap, md.FraudScoreThreshold = nil, GuildGroupRoles{}, 0
				md.KickPlayerAllowPrivates, md.AuditChannelID = nil, ""
			}},
		{"a map, an object and a list are replaced whole", `{"matchmaking_channel_ids":{"arena":"9"},"roles":{"auditor":"auditors"},"allowed_features":["c"]}`,
			func(md *GroupMetadata) {
				md.MatchmakingChannelIDs, md.RoleMap, md.AllowedFeatures = map[string]string{"arena": "9"}, GuildGroupRoles{Auditor: "auditors"}, []string{"c"}
			}},
		{"a name in another case", `{"Fraud_Score_Threshold":50}`, func(md *GroupMetadata) { md.FraudScoreThreshold = 50 }},
		{"the guild's and the owner's ID are never the request's", `{"guild_id":"other","owner_id":"other"}`, func(*GroupMetadata) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuildUpdateTest(t)
			if _, code := g.update(tc.metadata); code != 0 {
				t.Fatalf("refused with code %d", code)
			}
			if got, want := g.stored(), g.want(tc.change); got != want {
				t.Errorf("stored\n%s\nwant\n%s", got, want)
			}
		})
	}

	g := newGuildUpdateTest(t)
	before := g.stored()
	if _, code := g.update(`{"audit_channel_id":"9","fraud_score_threshold":"high"}`); code != StatusInvalidArgument {
		t.Errorf("a value of the wrong kind: code %d, want %d", code, StatusInvalidArgument)
	}
	if after := g.stored(); after != before {
		t.Errorf("a refused request wrote\n%s", after)
	}
}

// The web page saves the settings it was shown with its edits on top. The portal's door cuts the loadout lists from what
// the page is shown, so they are missing from what it sends back.
func TestGuildGroupUpdateRPC_ACutPageWipesNothing(t *testing.T) {
	g := newGuildUpdateTest(t)
	out, code := g.update(`{}`) // answers with the guild as the page loads it
	if code != 0 {
		t.Fatalf("refused with code %d", code)
	}
	var shown struct {
		GuildGroup map[string]json.RawMessage `json:"guild_group"`
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	for _, cut := range []string{"group", "state", "loadout_command_usernames", "loadout_command_user_ids"} {
		if _, ok := shown.GuildGroup[cut]; !ok {
			t.Fatalf("precondition: the page is not shown %s", cut)
		}
		delete(shown.GuildGroup, cut)
	}
	shown.GuildGroup["block_vpn_users"] = json.RawMessage("false")
	sent, _ := json.Marshal(shown.GuildGroup)
	if _, code := g.update(string(sent)); code != 0 {
		t.Fatalf("refused with code %d", code)
	}
	if got, want := g.stored(), g.want(func(md *GroupMetadata) { md.BlockVPNUsers = false }); got != want {
		t.Errorf("stored\n%s\nwant\n%s", got, want)
	}
}

// The account age limit has an old name, which counts while the new one is 0.
func TestGuildGroupUpdateRPC_AccountAgeByItsOldName(t *testing.T) {
	for metadata, want := range map[string]int{
		`{"block_vpn_users":true}`:                                             30,
		`{"minimum_discord_account_age_days":0}`:                               0,
		`{"minimum_discord_account_age_days":14}`:                              14,
		`{"minimum_discord_account_age_days":null}`:                            0,
		`{"minimum_discord_account_age_days":0,"minimum_account_age_days":30}`: 30,
	} {
		g := newGuildUpdateTest(t, func(md *GroupMetadata) { md.MinimumDiscordAccountAgeDays, md.LegacyMinimumAccountAgeDays = 0, 30 })
		if _, code := g.update(metadata); code != 0 {
			t.Fatalf("%s: refused with code %d", metadata, code)
		}
		md := &GroupMetadata{}
		if err := json.Unmarshal([]byte(g.stored()), md); err != nil {
			t.Fatal(err)
		}
		if got := md.MinimumDiscordAccountAge(); got != want {
			t.Errorf("%s: a limit of %d days, want %d", metadata, got, want)
		}
	}
}
