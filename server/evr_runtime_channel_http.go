package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// EVR-Runtime update channels. Every player gets "stable" (releases built from the GitHub branch Main). Members of
// the system group GroupGlobalBetaTesters get "beta" (releases built from the branch DevTest): global operators put
// players in with the Discord command /beta.
//
// The loader (hid.dll) asks at boot, with the Bearer token from /evr/runtime/token:
//
//	GET /evr/runtime/channel -> {"channel":"stable"} or {"channel":"beta","feed":"<url of the beta manifest>"}
//
// The beta manifest is signed for channel "beta", so a stable loader never takes it, and a beta loader never takes
// a stable manifest from the beta feed. The feed URL comes from the runtime env EVR_BETA_FEED (default: the rolling
// "devtest" release on GitHub).
const (
	runtimeChannelHTTPPath = "/evr/runtime/channel"
	runtimeBetaFeedEnv     = "EVR_BETA_FEED"
	runtimeBetaFeedDefault = "https://github.com/echo-vrce/EVR-Runtime/releases/download/devtest/manifest.signed.json"

	GroupGlobalBetaTesters = "Global Beta Testers"
)

// runtimeChannelDeps lets tests stand in for the token check and the group lookup.
type runtimeChannelDeps struct {
	// user returns the account id of a valid, unexpired Bearer token.
	user func(r *http.Request) (string, bool)
	// isBeta reports whether the account is in GroupGlobalBetaTesters.
	isBeta func(ctx context.Context, userID string) (bool, error)
	feed   string
}

// NewRuntimeChannelHTTPHandler serves runtimeChannelHTTPPath.
func NewRuntimeChannelHTTPHandler(logger runtime.Logger, deps runtimeChannelDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &routeRecorder{ResponseWriter: w}
		message := "runtime channel request"
		fields := map[string]interface{}{}
		defer func() { recordRoute(logger, message, r, rec, start, fields) }()

		if r.Method != http.MethodGet {
			rec.Header().Set("Allow", http.MethodGet)
			http.Error(rec, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		userID, ok := deps.user(r)
		if !ok {
			http.Error(rec, "unauthorized", http.StatusUnauthorized)
			return
		}
		fields["user_id"] = userID
		beta, err := deps.isBeta(r.Context(), userID)
		if err != nil {
			message = "runtime channel request failed"
			fields["error"] = err.Error()
			http.Error(rec, "internal error", http.StatusInternalServerError)
			return
		}
		reply := map[string]string{"channel": "stable"}
		if beta {
			reply = map[string]string{"channel": "beta", "feed": deps.feed}
		}
		fields["channel"] = reply["channel"]
		body, _ := json.Marshal(reply)
		rec.Header().Set("Content-Type", "application/json")
		rec.Header().Set("Cache-Control", "no-store")
		_, _ = rec.Write(body)
	}
}

// RegisterRuntimeChannelHTTP registers runtimeChannelHTTPPath (GET) on the runtime's HTTP router.
func RegisterRuntimeChannelHTTP(logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, vars map[string]string, initializer runtime.Initializer) error {
	gonk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok {
		return errors.New("the runtime channel route needs the Go runtime module")
	}
	key := []byte(gonk.config.GetSession().EncryptionKey)
	feed := strings.TrimSpace(vars[runtimeBetaFeedEnv])
	if feed == "" {
		feed = runtimeBetaFeedDefault
	}
	deps := runtimeChannelDeps{
		user: func(r *http.Request) (string, bool) {
			const prefix = "Bearer "
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, prefix) {
				return "", false
			}
			userID, _, _, exp, _, _, ok := parseToken(key, strings.TrimPrefix(auth, prefix))
			if !ok || exp < time.Now().Unix() {
				return "", false
			}
			return userID.String(), true
		},
		isBeta: func(ctx context.Context, userID string) (bool, error) {
			return CheckSystemGroupMembership(ctx, db, userID, GroupGlobalBetaTesters)
		},
		feed: feed,
	}
	logger.WithField("beta_feed", feed).Info("runtime channel route " + runtimeChannelHTTPPath)
	return initializer.RegisterHttp(runtimeChannelHTTPPath, NewRuntimeChannelHTTPHandler(logger, deps), http.MethodGet)
}

// systemGroupID returns the id of the system group called name.
func systemGroupID(ctx context.Context, db *sql.DB, name string) (string, error) {
	var id string
	err := db.QueryRowContext(ctx, "SELECT id FROM groups WHERE lang_tag = $1 AND name = $2 LIMIT 1", SystemGroupLangTag, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("system group " + name + " does not exist")
	}
	return id, err
}
