package server

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/heroiclabs/nakama-common/runtime"
)

// Two calls give every queued player's matchmaking data and one starts a match with whatever players the caller names.
// Nothing of the game calls them, so they are the global operators'.
func TestMatchmakingRPCs_AreTheOperators(t *testing.T) {
	e := newSessionVarsEnv(t)
	callers := map[string]string{"a player": "", "a developer": GroupGlobalDevelopers, "a bot": GroupGlobalBots, "an operator": GroupGlobalOperators}
	for name, group := range callers {
		callers[name] = portalTestUser(t, e.db)
		if group != "" {
			e.rights(t, callers[name], group)
		}
	}

	checked := 0
	for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
		switch r.ID {
		case "matchmaker/candidates", "matchmaker/stream", "match/build":
		default:
			continue
		}
		checked++
		for name, callerID := range callers {
			reached := false
			call := WithRPCAuthorization(r.ID, *r.Permission, func(context.Context, runtime.Logger, *sql.DB, runtime.NakamaModule, string) (string, error) {
				reached = true
				return "", nil
			})
			ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, callerID) //nolint:staticcheck
			_, err := call(ctx, NewRuntimeGoLogger(loggerForTest(t)), e.db, e.nk, "{}")
			if name == "an operator" {
				if err != nil || !reached {
					t.Errorf("%s: %s was refused: %v", r.ID, name, err)
				}
				continue
			}
			var rerr *runtime.Error
			if reached || !errors.As(err, &rerr) || rerr.Code != StatusPermissionDenied {
				t.Errorf("%s: %s reached the call: %t, error %v", r.ID, name, reached, err)
			}
		}
	}
	if checked != 3 {
		t.Errorf("%d of the 3 calls are registered", checked)
	}
}
