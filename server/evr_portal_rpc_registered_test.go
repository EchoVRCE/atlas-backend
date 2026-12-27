package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// The web portal's calls as a client reaches them: through the registered authorization, with the global operator known
// from the database and not from the test.
func TestPortalRPCs_AsRegistered(t *testing.T) {
	f := newMatchmakerStateFixture(t)
	db, nk := portalTestNK(t)
	player, stranger, operator := portalTestUser(t, db), portalTestUser(t, db), portalTestUser(t, db)
	device := fmt.Sprintf("OVR-ORG-%d", time.Now().UnixNano())
	if err := nk.LinkDevice(context.Background(), player, device); err != nil {
		t.Fatal(err)
	}
	if err := nk.LinkDevice(context.Background(), player, device+"0"); err != nil {
		t.Fatal(err)
	}

	portalTestExec(t, db, `INSERT INTO groups (id, creator_id, name, lang_tag, edge_count, max_count)
		VALUES ($1, $2, $3, $4, 1, 1000000) ON CONFLICT (name) DO NOTHING`, uuid.Must(uuid.NewV4()), uuid.Nil, GroupGlobalOperators, SystemGroupLangTag)
	portalTestExec(t, db, `INSERT INTO group_edge (source_id, position, destination_id, state)
		SELECT $1, $2, id, 2 FROM groups WHERE name = $3`, operator, time.Now().UnixNano(), GroupGlobalOperators)

	logger := NewRuntimeGoLogger(loggerForTest(t))
	call := func(rpcID, callerID, payload string) (string, int) {
		t.Helper()
		for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
			if r.ID != rpcID {
				continue
			}
			ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, callerID)
			out, err := WithRPCAuthorization(r.ID, *r.Permission, r.Handler)(ctx, logger, db, nk, payload)
			if err == nil {
				return out, 0
			}
			var rerr *runtime.Error
			if !errors.As(err, &rerr) {
				t.Fatalf("%s: not a runtime error: %v", rpcID, err)
			}
			return out, rerr.Code
		}
		t.Fatalf("%s is not registered", rpcID)
		return "", 0
	}

	for caller, want := range map[string]int{operator: 3, f.solo.String(): 1, f.member.String(): 1, stranger: 0} {
		out, code := call("matchmaker/state", caller, "{}")
		var resp MatchmakerStateResponse
		if err := json.Unmarshal([]byte(out), &resp); code != 0 || err != nil || len(resp.Index) != want {
			t.Errorf("matchmaker/state: %d tickets, code %d, error %v; want %d tickets", len(resp.Index), code, err, want)
		}
	}

	unlink := fmt.Sprintf(`{"user_id":%q,"device_id":%q}`, player, device)
	alternates := fmt.Sprintf(`{"user_id":%q}`, player)
	for _, tc := range []struct {
		rpcID, caller, payload string
		want                   int
	}{
		{"account/unlink/device", stranger, unlink, StatusPermissionDenied},
		{"account/unlink/device", operator, unlink, 0},
		{"account/alternates", stranger, alternates, StatusPermissionDenied},
		{"account/alternates", player, alternates, StatusPermissionDenied},
		{"account/alternates", operator, alternates, 0},
		{"guild/group/lookup", stranger, `{"discord_guild_id":"no such server"}`, StatusNotFound},
		{"player/settings/default_guild", stranger, fmt.Sprintf(`{"guild_id":%q}`, uuid.Must(uuid.NewV4())), StatusPermissionDenied},
	} {
		if out, code := call(tc.rpcID, tc.caller, tc.payload); code != tc.want {
			t.Errorf("%s: code %d (%q), want %d", tc.rpcID, code, out, tc.want)
		}
	}
	if got := unlinkTestDevices(t, db, player); len(got) != 1 || got[0] != device+"0" {
		t.Errorf("devices left = %v, want the other one", got)
	}
	if out, code := call("get_client_role", operator, "{}"); code != 0 || !strings.Contains(out, GroupGlobalOperators) || !strings.Contains(out, `"auditor_guilds":[]`) {
		t.Errorf("get_client_role: %q, code %d", out, code)
	}
}
