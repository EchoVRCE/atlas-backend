package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

// The web portal's RPCs against a real database: users, guilds and stored objects as the server leaves them.

type rpcFunction func(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error)

// portalTestStatusRegistry is a status registry in which nobody is online.
type portalTestStatusRegistry struct{ StatusRegistry }

func (portalTestStatusRegistry) FillOnlineUsers([]*api.User) {}
func (portalTestStatusRegistry) IsOnline(uuid.UUID) bool     { return false }

func portalTestNK(t *testing.T) (*sql.DB, *RuntimeGoNakamaModule) {
	t.Helper()
	db, nk := unlinkTestNK(t)
	nk.statusRegistry = portalTestStatusRegistry{}
	return db, nk
}

func portalTestExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func portalTestUser(t *testing.T, db *sql.DB) string {
	t.Helper()
	uid := uuid.Must(uuid.NewV4())
	InsertUser(t, db, uid)
	return uid.String()
}

func portalTestObject(t *testing.T, db *sql.DB, collection, key, userID string, value any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s/%s: %v", collection, key, err)
	}
	portalTestExec(t, db, "INSERT INTO storage (collection, key, user_id, value, version, read, write) VALUES ($1, $2, $3, $4, 'v1', 0, 0)",
		collection, key, userID, string(b))
}

// portalTestGuild is a guild group with its metadata, the role cache the bot stores, and its members.
func portalTestGuild(t *testing.T, db *sql.DB, md *GroupMetadata, roles map[string][]string, members ...string) string {
	t.Helper()
	saved := ServiceSettings()
	ServiceSettingsUpdate(&ServiceSettingsData{DiscordBotUserID: uuid.Nil.String()})
	t.Cleanup(func() { ServiceSettingsUpdate(saved) })

	groupID := uuid.Must(uuid.NewV4()).String()
	metadata, err := json.Marshal(md)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	portalTestExec(t, db, `INSERT INTO groups (id, creator_id, name, lang_tag, avatar_url, metadata, edge_count, max_count)
		VALUES ($1, $2, $3, $4, 'https://example.invalid/avatar.png', $5, $6, 100)`,
		groupID, uuid.Nil, "guild "+groupID, GuildGroupLangTag, string(metadata), len(members)+1)
	for _, member := range members {
		portalTestExec(t, db, "INSERT INTO group_edge (source_id, position, destination_id, state) VALUES ($1, $2, $3, 2), ($3, $2, $1, 2)",
			member, time.Now().UnixNano(), groupID)
	}

	state := &GuildGroupState{GroupID: groupID, RoleCache: make(map[string]map[string]bool)}
	for role, userIDs := range roles {
		state.RoleCache[role] = make(map[string]bool)
		for _, userID := range userIDs {
			state.RoleCache[role][userID] = true
		}
	}
	portalTestObject(t, db, StorageCollectionState, groupID, uuid.Nil.String(), state)
	return groupID
}

// portalTestCall calls an RPC as callerID and returns the error's code, 0 for none.
func portalTestCall(t *testing.T, fn rpcFunction, db *sql.DB, nk runtime.NakamaModule, callerID string, operator bool, payload string) (string, int) {
	t.Helper()
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, callerID)
	ctx = WithUserPermissions(ctx, &UserPermissions{IsGlobalOperator: operator})
	out, err := fn(ctx, NewRuntimeGoLogger(loggerForTest(t)), db, nk, payload)
	if err == nil {
		return out, 0
	}
	var rerr *runtime.Error
	if !errors.As(err, &rerr) {
		t.Fatalf("not a runtime error, so the caller would see an internal error: %v", err)
	}
	if out != "" {
		t.Errorf("an error with an answer beside it: %q", out)
	}
	return out, rerr.Code
}

// portalTestNoSession checks that the RPC, as registered and by itself, refuses a call with no session.
func portalTestNoSession(t *testing.T, rpcID string, fn rpcFunction, payload string) {
	t.Helper()
	logger := NewRuntimeGoLogger(loggerForTest(t))
	calls := map[string]rpcFunction{"handler": fn}
	for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
		if r.ID == rpcID && r.Permission != nil {
			calls["registered"] = WithRPCAuthorization(r.ID, *r.Permission, r.Handler)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("%s is not registered with a permission", rpcID)
	}
	for name, call := range calls {
		out, err := call(context.Background(), logger, nil, nil, payload)
		var rerr *runtime.Error
		if !errors.As(err, &rerr) || rerr.Code != StatusUnauthenticated || out != "" {
			t.Errorf("%s (%s): a call with no session got (%q, %v), want the unauthenticated error", rpcID, name, out, err)
		}
	}
}
