package server

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"
)

func TestGuildGroupLookupRPC(t *testing.T) {
	db, nk := portalTestNK(t)
	player, owner := portalTestUser(t, db), portalTestUser(t, db)
	guildID := fmt.Sprint(100_000_000_000_000_000 + rand.Int64N(100_000_000_000_000_000))
	groupID := portalTestGuild(t, db, &GroupMetadata{GuildID: guildID, OwnerID: owner, AuditChannelID: "secret-channel"}, nil, owner)

	out, code := portalTestCall(t, GuildGroupLookupRPC, db, nk, player, false, fmt.Sprintf(`{"discord_guild_id":%q}`, guildID))
	if code != 0 {
		t.Fatalf("refused with code %d", code)
	}
	got := make(map[string]string)
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"group_id": groupID, "name": "guild " + groupID, "avatar_url": "https://example.invalid/avatar.png", "discord_guild_id": guildID}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("answer = %v, want exactly %v", got, want)
	}

	for payload, want := range map[string]int{
		`{"discord_guild_id":"` + guildID + `0"}`: StatusNotFound, // the page takes HTTP 404 for "no such guild"
		`{"discord_guild_id":""}`:                 StatusInvalidArgument,
		`{}`:                                      StatusInvalidArgument,
		``:                                        StatusInvalidArgument,
	} {
		if _, code := portalTestCall(t, GuildGroupLookupRPC, db, nk, player, false, payload); code != want {
			t.Errorf("request %q got code %d, want %d", payload, code, want)
		}
	}
}

func TestGuildGroupLookupRPC_NoSessionRefused(t *testing.T) {
	portalTestNoSession(t, "guild/group/lookup", GuildGroupLookupRPC, `{"discord_guild_id":"1"}`)
}
