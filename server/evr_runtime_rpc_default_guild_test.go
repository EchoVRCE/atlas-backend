package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gofrs/uuid/v5"
)

func TestPlayerDefaultGuildRPC(t *testing.T) {
	db, nk := portalTestNK(t)
	nk.metrics, nk.storageIndex = metrics, storageIdx
	player, other := portalTestUser(t, db), portalTestUser(t, db)
	first := portalTestGuild(t, db, &GroupMetadata{GuildID: "1", OwnerID: other}, nil, player, other)
	second := portalTestGuild(t, db, &GroupMetadata{GuildID: "2", OwnerID: other}, nil, player, other)
	notMine := portalTestGuild(t, db, &GroupMetadata{GuildID: "3", OwnerID: other}, nil, other)

	// What a login reads, and what the page gets with the account.
	check := func(when, userID, want string) {
		t.Helper()
		profile, err := EVRProfileLoad(context.Background(), nk, userID)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		var metadata struct {
			ActiveGroupID string `json:"active_group_id"`
		}
		if err := json.Unmarshal([]byte(profile.account.GetUser().GetMetadata()), &metadata); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if got := profile.GetActiveGroupID().String(); got != want || uuid.FromStringOrNil(metadata.ActiveGroupID).String() != want {
			t.Errorf("%s: active group %s, in the account's metadata %q, want %s", when, got, metadata.ActiveGroupID, want)
		}
	}
	check("before", player, uuid.Nil.String())

	for _, guildID := range []string{first, second} {
		out, code := portalTestCall(t, PlayerDefaultGuildRPC, db, nk, player, false, fmt.Sprintf(`{"guild_id":%q}`, guildID))
		if want := fmt.Sprintf(`{"guild_id":%q}`, guildID); code != 0 || out != want {
			t.Fatalf("a guild I am in: %q, code %d, want %q", out, code, want)
		}
		check("a guild I am in", player, guildID)
	}

	for _, guildID := range []string{notMine, uuid.Must(uuid.NewV4()).String(), "not-an-id"} {
		if _, code := portalTestCall(t, PlayerDefaultGuildRPC, db, nk, player, false, fmt.Sprintf(`{"guild_id":%q}`, guildID)); code != StatusPermissionDenied {
			t.Errorf("guild %s: code %d, want %d", guildID, code, StatusPermissionDenied)
		}
	}
	if _, code := portalTestCall(t, PlayerDefaultGuildRPC, db, nk, player, false, ""); code != StatusInvalidArgument {
		t.Errorf("no request: code %d, want %d", code, StatusInvalidArgument)
	}
	check("after the refusals", player, second)

	// It is always the caller's own setting, whoever the request names.
	if _, code := portalTestCall(t, PlayerDefaultGuildRPC, db, nk, player, true, fmt.Sprintf(`{"guild_id":%q,"user_id":%q}`, first, other)); code != 0 {
		t.Errorf("code %d", code)
	}
	check("the caller", player, first)
	check("the player named", other, uuid.Nil.String())

	if out, code := portalTestCall(t, PlayerDefaultGuildRPC, db, nk, player, false, `{"guild_id":""}`); code != 0 || out != `{"guild_id":""}` {
		t.Errorf("clear: %q, code %d", out, code)
	}
	check("cleared", player, uuid.Nil.String())
}

func TestPlayerDefaultGuildRPC_NoSessionRefused(t *testing.T) {
	portalTestNoSession(t, "player/settings/default_guild", PlayerDefaultGuildRPC, `{"guild_id":""}`)
}
