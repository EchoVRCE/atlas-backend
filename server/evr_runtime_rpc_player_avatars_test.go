package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
)

func TestPlayerAvatars_NoSession(t *testing.T) {
	portalTestNoSession(t, "player/avatars", PlayerAvatarsRPC, `{"user_ids":["`+uuid.Must(uuid.NewV4()).String()+`"]}`)
}

func TestPlayerAvatars(t *testing.T) {
	db, nk := portalTestNK(t)
	near, far, bare, moderator, owner, negated, allocator, asked, operator := portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db),
		portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db)
	picture := func(userID string) string { return "https://cdn.example.invalid/avatars/d-" + userID + "/p.png" }
	for _, userID := range []string{near, far, asked} {
		portalTestExec(t, db, "UPDATE users SET custom_id = $1, avatar_url = $2, metadata = '{\"secret\":1}' WHERE id = $3", "d-"+userID, picture(userID), userID)
	}
	portalTestExec(t, db, "UPDATE users SET custom_id = NULL, avatar_url = NULL WHERE id = $1", bare)

	here := portalTestGuild(t, db, &GroupMetadata{GuildID: "g-" + near, OwnerID: owner, NegatedEnforcerIDs: []string{negated},
		RoleMap: GuildGroupRoles{Enforcer: "r-moderator", Allocator: "r-allocator", Member: "r-member"}},
		map[string][]string{"r-moderator": {moderator, negated}, "r-allocator": {allocator}, "r-member": {near}},
		near, bare, moderator, owner, negated, allocator)
	// Someone who only asked to join is not in the guild.
	portalTestExec(t, db, "INSERT INTO group_edge (source_id, position, destination_id, state) VALUES ($1, 1, $2, 3), ($2, 1, $1, 3)", asked, here)
	portalTestGuild(t, db, &GroupMetadata{GuildID: "g-" + far, OwnerID: far, RoleMap: GuildGroupRoles{Enforcer: "r-moderator"}}, nil, far)

	all, err := json.Marshal(PlayerAvatarsRequest{UserIDs: []string{near, far, bare, asked, near, uuid.Must(uuid.NewV4()).String()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, caller string
		operator     bool
		code         int
		sees         []string
	}{
		{"a global operator", operator, true, 0, []string{near, far, bare, asked}},
		{"a moderator", moderator, false, 0, []string{near, bare}},
		{"the guild's owner", owner, false, 0, []string{near, bare}},
		{"the owner of another guild", far, false, 0, []string{far}},
		{"a moderator whose rights the guild took back", negated, false, StatusPermissionDenied, nil},
		{"an allocator", allocator, false, StatusPermissionDenied, nil},
		{"a player", near, false, StatusPermissionDenied, nil},
	} {
		out, code := portalTestCall(t, PlayerAvatarsRPC, db, nk, tc.caller, tc.operator, string(all))
		if code != tc.code {
			t.Errorf("%s: code %d, want %d", tc.name, code, tc.code)
			continue
		}
		if code != 0 {
			continue
		}
		var resp PlayerAvatarsResponse
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(resp.Players))
		for _, p := range resp.Players {
			got = append(got, p.UserID)
			wantURL, wantID := picture(p.UserID), "d-"+p.UserID
			if p.UserID == bare {
				wantURL, wantID = "", ""
			}
			if p.AvatarURL != wantURL || p.DiscordID != wantID {
				t.Errorf("%s: a player with another's or no picture", tc.name)
			}
		}
		slices.Sort(got)
		slices.Sort(tc.sees)
		if !slices.Equal(got, tc.sees) {
			t.Errorf("%s: sees %d players, want %d", tc.name, len(got), len(tc.sees))
		}
		if strings.Contains(out, "secret") {
			t.Errorf("%s: metadata in the answer", tc.name)
		}
	}

	hundred := make([]string, playerAvatarsMaxIDs)
	for i := range hundred {
		hundred[i] = near
	}
	many, _ := json.Marshal(PlayerAvatarsRequest{UserIDs: hundred})
	if _, code := portalTestCall(t, PlayerAvatarsRPC, db, nk, operator, true, string(many)); code != 0 {
		t.Errorf("%d players: code %d", len(hundred), code)
	}
	tooMany, _ := json.Marshal(PlayerAvatarsRequest{UserIDs: append(hundred, near)})
	for name, payload := range map[string]string{
		"one more than the most": string(tooMany), "nobody": `{}`, "no body": ``, "an id that is none": `{"user_ids":["x"]}`,
		"an id written as a URN": `{"user_ids":["urn:uuid:` + near + `"]}`, "an id in braces": `{"user_ids":["{` + near + `}"]}`,
		"no player": `{"user_ids":["00000000-0000-0000-0000-000000000000"]}`,
	} {
		if _, code := portalTestCall(t, PlayerAvatarsRPC, db, nk, operator, true, payload); code != StatusInvalidArgument {
			t.Errorf("%s: code %d, want %d", name, code, StatusInvalidArgument)
		}
	}
}

// The answer's fields, exactly: a new one is a decision, for the web portal's proxy passes this answer whole.
func TestPlayerAvatars_AnswerFields(t *testing.T) {
	b, err := json.Marshal(PlayerAvatarsResponse{Players: []PlayerAvatar{{}}})
	if err != nil || string(b) != `{"players":[{"user_id":"","avatar_url":"","discord_id":""}]}` {
		t.Errorf("%s, %v", b, err)
	}
}
