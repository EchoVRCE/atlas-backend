package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
)

const (
	altTestIP      = "203.0.113.7"
	altTestIPv6    = "2001:db8::7"
	altTestXPID    = "OVR-ORG-1234567890"
	altTestSerial  = "1WMHH0TESTSERIAL"
	altTestProfile = "Meta Quest 2::WIFI::gpu::cpu::3::8::1::1"
)

func TestAccountAlternatesRPC(t *testing.T) {
	e := newSessionVarsEnv(t)
	db, nk := e.db, e.nk
	player, enforcer, member, owner, outsider := portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db)
	operator, developer, bot := portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db)
	e.rights(t, operator, GroupGlobalOperators)
	e.rights(t, developer, GroupGlobalDevelopers)
	e.rights(t, bot, GroupGlobalBots)
	alt1, alt2, gone := portalTestUser(t, db), portalTestUser(t, db), uuid.Must(uuid.NewV4()).String()

	md := &GroupMetadata{GuildID: "1", OwnerID: owner, RoleMap: GuildGroupRoles{Enforcer: "role-enforcer"}}
	portalTestGuild(t, db, md, map[string][]string{"role-enforcer": {enforcer}}, player, enforcer, member, owner)
	// An enforcer, but of a guild the player is not in.
	portalTestGuild(t, db, md, map[string][]string{"role-enforcer": {outsider}}, outsider, member)

	portalTestObject(t, db, LoginStorageCollection, LoginHistoryStorageKey, player, map[string]any{
		"client_ips": map[string]string{altTestIP: "2026-01-01T00:00:00Z"},
		"alternate_accounts": map[string]any{
			alt1: []any{map[string]any{"other_user_id": alt1, "items": []string{altTestIP, altTestXPID, altTestProfile}}},
			alt2: []any{map[string]any{"other_user_id": alt2, "items": []string{altTestSerial, altTestIP, altTestIPv6}}},
			gone: []any{map[string]any{"other_user_id": gone, "items": []string{altTestIP}}},
		},
	})
	payload := fmt.Sprintf(`{"user_id":%q}`, player)

	out, code := portalTestCallRegistered(t, db, nk, "account/alternates", operator, payload)
	if code != 0 {
		t.Fatalf("a global operator was refused with code %d", code)
	}
	// No value of the login history leaves the server.
	for _, secret := range []string{altTestIP, altTestIPv6, altTestXPID, altTestSerial, altTestProfile, "client_ips"} {
		if strings.Contains(out, secret) {
			t.Errorf("the answer carries %s: %s", secret, out)
		}
	}
	var resp AccountAlternatesRPCResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	items := make(map[string][]string)
	for _, a := range resp.Alternates {
		if len(a.Matches) != 1 || a.Username != a.UserID { // InsertUser's username is the id
			t.Fatalf("alternate = %+v", a)
		}
		items[a.UserID] = a.Matches[0].Items
	}
	if resp.UserID != player || len(items) != 2 || len(items[alt1]) != 3 || len(items[alt2]) != 3 {
		t.Fatalf("answer = %s, want the two accounts that exist with three items each", out)
	}
	for i, want := range []struct{ got, kind string }{
		{items[alt1][0], "IP address "}, {items[alt1][1], "headset ID "}, {items[alt1][2], "system profile "},
		{items[alt2][0], "headset serial number "}, {items[alt2][1], "IP address "}, {items[alt2][2], "IP address "},
	} {
		if !strings.HasPrefix(want.got, want.kind) {
			t.Errorf("item %d is %q, want %s", i, want.got, want.kind)
		}
	}
	if items[alt1][0] != items[alt2][1] || items[alt2][1] == items[alt2][2] {
		t.Errorf("one value must have one name, two values two: %v, %v", items[alt1], items[alt2])
	}
	if !slices.IsSortedFunc(resp.Alternates, func(a, b AccountAlternate) int { return strings.Compare(a.UserID, b.UserID) }) {
		t.Error("the order changes from call to call")
	}

	// Nobody else, the enforcers of the player's own guild included: the bot shows these accounts to global operators only.
	for name, caller := range map[string]string{"an enforcer of the player's guild": enforcer, "a member of the guild": member,
		"the guild's owner without the role": owner, "an enforcer of another guild": outsider, "the player": player,
		"a user in no guild": alt1, "a global developer": developer, "a global bot": bot} {
		if out, code := portalTestCallRegistered(t, db, nk, "account/alternates", caller, payload); code != StatusPermissionDenied || out != "" {
			t.Errorf("%s got code %d and %d bytes, want %d and none", name, code, len(out), StatusPermissionDenied)
		}
	}
}

func TestAccountAlternatesRPC_NoneAndBadRequests(t *testing.T) {
	db, nk := portalTestNK(t)
	player, operator := portalTestUser(t, db), portalTestUser(t, db)

	out, code := portalTestCall(t, AccountAlternatesRPC, db, nk, operator, true, fmt.Sprintf(`{"user_id":%q}`, player))
	if want := fmt.Sprintf(`{"user_id":%q,"alternates":[]}`, player); code != 0 || out != want {
		t.Errorf("a player with no login history: %q, code %d, want %q", out, code, want)
	}
	for _, payload := range []string{"", "{}", `{"user_id":"somebody"}`} {
		if _, code := portalTestCall(t, AccountAlternatesRPC, db, nk, operator, true, payload); code != StatusInvalidArgument {
			t.Errorf("request %q got code %d, want %d", payload, code, StatusInvalidArgument)
		}
	}
}

func TestAccountAlternatesRPC_NoSessionRefused(t *testing.T) {
	portalTestNoSession(t, "account/alternates", AccountAlternatesRPC, `{"user_id":"8d5b8d53-6b1f-4d6c-9d4a-5f1f6f9f6a10"}`)
}
