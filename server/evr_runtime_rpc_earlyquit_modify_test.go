package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/heroiclabs/nakama-common/runtime"
)

// portalTestCallRegistered calls an RPC as a client does, through its registered permission, with the caller's global
// roles read from the database. It returns the error's code, 0 for none.
func portalTestCallRegistered(t *testing.T, db *sql.DB, nk runtime.NakamaModule, rpcID, callerID, payload string) (string, int) {
	t.Helper()
	for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
		if r.ID != rpcID {
			continue
		}
		ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, callerID) //nolint:staticcheck
		out, err := WithRPCAuthorization(r.ID, *r.Permission, r.Handler)(ctx, NewRuntimeGoLogger(loggerForTest(t)), db, nk, payload)
		if err == nil {
			return out, 0
		}
		var rerr *runtime.Error
		if !errors.As(err, &rerr) {
			t.Fatalf("%s: not a runtime error, so the caller would see an internal error: %v", rpcID, err)
		}
		return out, rerr.Code
	}
	t.Fatalf("%s is not registered", rpcID)
	return "", 0
}

// A player's penalty and counters are one global state; a guild's own is the exemption.
func TestEarlyQuitModifyRPC_GlobalStateIsTheOperators(t *testing.T) {
	e := newSessionVarsEnv(t)
	e.nk.storageIndex, e.nk.metrics = storageIdx, metrics
	ctx := context.Background()
	player, enforcer, operator, bot := portalTestUser(t, e.db), portalTestUser(t, e.db), portalTestUser(t, e.db), portalTestUser(t, e.db)
	e.rights(t, operator, GroupGlobalOperators)
	e.rights(t, bot, GroupGlobalBots)
	enforced := &GroupMetadata{GuildID: GenerateString(), RoleMap: GuildGroupRoles{Enforcer: "enforcers"}}
	guild := portalTestGuild(t, e.db, enforced, map[string][]string{"enforcers": {enforcer}}, enforcer, player)
	otherGuild := portalTestGuild(t, e.db, &GroupMetadata{GuildID: GenerateString(), RoleMap: GuildGroupRoles{Enforcer: "enforcers"}}, nil, player)

	state := NewEarlyQuitPlayerState()
	state.NumEarlyQuits, state.NumSteadyMatches, state.NumSteadyEarlyQuits, state.PenaltyLevel = 7, 40, 5, 1
	if err := StorableWrite(ctx, e.nk, player, state); err != nil {
		t.Fatal(err)
	}
	raw := func() (value string) {
		t.Helper()
		if err := e.db.QueryRow("SELECT value FROM storage WHERE collection = $1 AND key = $2 AND user_id = $3",
			StorageCollectionEarlyQuit, StorageKeyEarlyQuit, player).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	// global is the stored state without what the guilds keep in it.
	global := func() string {
		t.Helper()
		m := map[string]any{}
		if err := json.Unmarshal([]byte(raw()), &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "guild_overrides")
		b, _ := json.Marshal(m)
		return string(b)
	}
	modify := func(callerID, groupID, action string) int {
		t.Helper()
		_, code := portalTestCallRegistered(t, e.db, e.nk, "earlyquit/modify", callerID,
			fmt.Sprintf(`{"group_id":%q,"target_user_id":%q,"moderator_notes":"note","action":%s}`, groupID, player, action))
		return code
	}

	before, beforeGlobal := raw(), global()
	for name, callerID := range map[string]string{"an enforcer of the guild": enforcer, "a global bot": bot} {
		for _, action := range []string{`"set_penalty","penalty_level":3`, `"set_penalty","penalty_level":0`, `"reset"`} {
			if code := modify(callerID, guild, action); code != StatusPermissionDenied {
				t.Errorf("%s, %s: code %d, want %d", name, action, code, StatusPermissionDenied)
			}
		}
	}
	if code := modify(enforcer, otherGuild, `"set_exempt","exempt":true`); code != StatusPermissionDenied {
		t.Errorf("an exemption in a guild where the caller is no enforcer: code %d, want %d", code, StatusPermissionDenied)
	}
	if after := raw(); after != before {
		t.Errorf("a refused call wrote:\n%s\nwas\n%s", after, before)
	}

	// The enforcer keeps the guild's own.
	for _, exempt := range []bool{true, false} {
		if code := modify(enforcer, guild, fmt.Sprintf(`"set_exempt","exempt":%t`, exempt)); code != 0 {
			t.Fatalf("set_exempt %t: code %d", exempt, code)
		}
		if err := StorableRead(ctx, e.nk, player, state, false); err != nil {
			t.Fatal(err)
		}
		if state.IsExempt(guild) != exempt || state.IsExempt(otherGuild) {
			t.Errorf("set_exempt %t: exempt here %t, in the other guild %t", exempt, state.IsExempt(guild), state.IsExempt(otherGuild))
		}
		if after := global(); after != beforeGlobal {
			t.Errorf("set_exempt %t changed the global state:\n%s\nwas\n%s", exempt, after, beforeGlobal)
		}
	}

	// The operator has both, as before.
	if code := modify(operator, guild, `"set_penalty","penalty_level":3`); code != 0 {
		t.Fatalf("an operator's set_penalty: code %d", code)
	}
	state = NewEarlyQuitPlayerState()
	if err := StorableRead(ctx, e.nk, player, state, false); err != nil {
		t.Fatal(err)
	}
	if o := state.GuildOverrides[guild]; state.PenaltyLevel != 3 || !state.IsPenaltyActive() || o == nil || o.PenaltyLevel == nil || *o.PenaltyLevel != 3 {
		t.Errorf("after an operator's set_penalty: level %d, active %t, override %+v", state.PenaltyLevel, state.IsPenaltyActive(), o)
	}
	if code := modify(operator, guild, `"reset"`); code != 0 {
		t.Fatalf("an operator's reset: code %d", code)
	}
	state = NewEarlyQuitPlayerState()
	if err := StorableRead(ctx, e.nk, player, state, false); err != nil {
		t.Fatal(err)
	}
	if state.PenaltyLevel != 0 || state.NumEarlyQuits != 0 || state.IsPenaltyActive() || state.GuildOverrides[guild] != nil {
		t.Errorf("after an operator's reset: %+v", state.GuildOverrides[guild])
	}
}
