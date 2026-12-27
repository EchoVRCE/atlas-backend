package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/internal/intents"
	"github.com/heroiclabs/nakama/v3/server/socialauth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// What a session keeps over a refresh. Two calls refresh a session: POST /v2/account/session/refresh (the web portal)
// and account/authenticate/password with a refresh token. The game's tokens use neither.
type sessionVarsEnv struct {
	db  *sql.DB
	nk  *RuntimeGoNakamaModule
	api *ApiServer
}

func newSessionVarsEnv(t *testing.T) *sessionVarsEnv {
	t.Helper()
	db, nk := portalTestNK(t)
	nk.sessionCache = NewLocalSessionCache(3_600, 7_200)
	t.Cleanup(nk.sessionCache.Stop)
	return &sessionVarsEnv{db: db, nk: nk, api: &ApiServer{logger: nk.logger, db: db, config: nk.config, sessionCache: nk.sessionCache,
		runtime: &Runtime{beforeReqFunctions: &RuntimeBeforeReqFunctions{}, afterReqFunctions: &RuntimeAfterReqFunctions{}, nk: nk}}}
}

// rights makes these the system groups the account is in, and no others.
func (e *sessionVarsEnv) rights(t *testing.T, userID string, groups ...string) {
	t.Helper()
	portalTestExec(t, e.db, "DELETE FROM group_edge WHERE source_id = $1 AND destination_id IN (SELECT id FROM groups WHERE lang_tag = $2)",
		userID, SystemGroupLangTag)
	for _, name := range groups {
		portalTestExec(t, e.db, `INSERT INTO groups (id, creator_id, name, lang_tag, edge_count, max_count)
			VALUES ($1, $2, $3, $4, 1, 1000000) ON CONFLICT (name) DO NOTHING`, uuid.Must(uuid.NewV4()), uuid.Nil, name, SystemGroupLangTag)
		portalTestExec(t, e.db, `INSERT INTO group_edge (source_id, position, destination_id, state)
			SELECT $1, $2, id, 2 FROM groups WHERE name = $3`, userID, time.Now().UnixNano(), name)
	}
}

// webSignIn is the session POST /v2/account/authenticate/custom gives this account.
func (e *sessionVarsEnv) webSignIn(t *testing.T, userID string) *api.Session {
	t.Helper()
	vars, err := socialauth.SetUpSessionVars(context.Background(), e.db, userID)
	if err != nil {
		t.Fatal(err)
	}
	tokenID, now := uuid.Must(uuid.NewV4()).String(), time.Now().Unix()
	token, exp := generateToken(e.nk.config, tokenID, now, userID, userID, vars)
	refreshToken, refreshExp := generateRefreshToken(e.nk.config, tokenID, now, userID, userID, vars)
	e.nk.sessionCache.Add(uuid.FromStringOrNil(userID), exp, tokenID, refreshExp, tokenID)
	return &api.Session{Token: token, RefreshToken: refreshToken}
}

// passwordCall calls account/authenticate/password.
func (e *sessionVarsEnv) passwordCall(t *testing.T, payload string) *api.Session {
	t.Helper()
	out, err := AuthenticatePasswordRPC(context.Background(), NewRuntimeGoLogger(loggerForTest(t)), e.db, e.nk, payload)
	if err != nil {
		t.Fatalf("account/authenticate/password: %v", err)
	}
	session := &api.Session{}
	if err := json.Unmarshal([]byte(out), session); err != nil {
		t.Fatal(err)
	}
	return session
}

// refreshers are the two calls that refresh a session.
func (e *sessionVarsEnv) refreshers(t *testing.T) map[string]func(refreshToken string) *api.Session {
	return map[string]func(string) *api.Session{
		"account/session/refresh": func(refreshToken string) *api.Session {
			t.Helper()
			session, err := e.api.SessionRefresh(context.Background(), &api.SessionRefreshRequest{Token: refreshToken})
			if err != nil {
				t.Fatalf("account/session/refresh: %v", err)
			}
			return session
		},
		"account/authenticate/password": func(refreshToken string) *api.Session {
			t.Helper()
			return e.passwordCall(t, fmt.Sprintf(`{"refresh_token":%q}`, refreshToken))
		},
	}
}

// sessionTestVars returns the vars of a session, which its refresh token must carry too.
func sessionTestVars(t *testing.T, session *api.Session) map[string]string {
	t.Helper()
	_, _, vars, _, _, _, ok := parseToken([]byte(cfg.GetSession().EncryptionKey), session.Token)
	_, _, refreshVars, _, _, _, refreshOK := parseToken([]byte(cfg.GetSession().RefreshEncryptionKey), session.RefreshToken)
	if !ok || !refreshOK || !maps.Equal(vars, refreshVars) {
		t.Fatalf("a session with vars %v (valid %t) and a refresh token with vars %v (valid %t)", vars, ok, refreshVars, refreshOK)
	}
	return vars
}

func TestSessionRefresh_NeverTakesVarsFromTheRequest(t *testing.T) {
	e := newSessionVarsEnv(t)
	player := portalTestUser(t, e.db)
	session := e.webSignIn(t, player)
	all := intents.Intent{GuildMatches: true, Matches: true, StorageObjects: true, IsGlobalBot: true, IsGlobalOperator: true, IsGlobalDeveloper: true}
	forged := map[string]string{"int": all.String(), "memberships": "{}", "did": "100000000000000001", "anything": "else"}

	for i := range 2 { // the second starts from the first one's token
		var err error
		if session, err = e.api.SessionRefresh(context.Background(), &api.SessionRefreshRequest{Token: session.RefreshToken, Vars: forged}); err != nil {
			t.Fatal(err)
		}
		if vars := sessionTestVars(t, session); len(vars) != 0 {
			t.Fatalf("refresh %d: an ordinary player's session has the vars %v, taken from the request", i+1, vars)
		}
	}
}

// The web session's rights are the account's at each refresh, by either call.
func TestSessionRefresh_RecomputesTheAccountsRights(t *testing.T) {
	e := newSessionVarsEnv(t)
	for name, refresh := range e.refreshers(t) {
		t.Run(name, func(t *testing.T) {
			account := portalTestUser(t, e.db)
			e.rights(t, account, GroupGlobalOperators, GroupGlobalDevelopers)
			first := e.webSignIn(t, account)
			both := intents.Intent{IsGlobalOperator: true, IsGlobalDeveloper: true}
			if vars := sessionTestVars(t, first); vars["int"] != both.String() {
				t.Fatalf("precondition: signed in with the vars %v", vars)
			}

			newest := first
			for _, step := range []struct {
				now    string
				groups []string
				want   intents.Intent
			}{
				{"both, as at the sign-in", []string{GroupGlobalOperators, GroupGlobalDevelopers}, both},
				{"no operator any more", []string{GroupGlobalDevelopers}, intents.Intent{IsGlobalDeveloper: true}},
				{"neither any more", nil, intents.Intent{}},
				{"an operator again", []string{GroupGlobalOperators}, intents.Intent{IsGlobalOperator: true}},
			} {
				e.rights(t, account, step.groups...)
				want := map[string]string{}
				if step.want != (intents.Intent{}) {
					want["int"] = step.want.String()
				}
				// The first token still says what the account was at its sign-in.
				if vars := sessionTestVars(t, refresh(first.RefreshToken)); !maps.Equal(vars, want) {
					t.Errorf("%s: refreshed from the first token: vars %v, want %v", step.now, vars, want)
				}
				newest = refresh(newest.RefreshToken)
				if vars := sessionTestVars(t, newest); !maps.Equal(vars, want) {
					t.Errorf("%s: refreshed from the newest token: vars %v, want %v", step.now, vars, want)
				}
			}
		})
	}
}

// A password session (a developer's bot, or a game server with no intents) keeps what its sign-in gives, computed again.
func TestSessionRefresh_PasswordSessionGetsWhatItsSignInGives(t *testing.T) {
	e := newSessionVarsEnv(t)
	for name, refresh := range e.refreshers(t) {
		t.Run(name, func(t *testing.T) {
			username := GenerateString()
			bot, _, _, err := e.nk.AuthenticateEmail(context.Background(), username+"@example.invalid", "test-password", username, true)
			if err != nil {
				t.Fatal(err)
			}
			guild := portalTestGuild(t, e.db, &GroupMetadata{GuildID: GenerateString(), RoleMap: GuildGroupRoles{ServerHost: "hosts"}},
				map[string][]string{"hosts": {bot}}, bot)
			gg, err := GuildGroupLoad(context.Background(), e.nk, guild)
			if err != nil || !gg.IsServerHost(bot) {
				t.Fatalf("precondition: %v, server host %t", err, err == nil && gg.IsServerHost(bot))
			}
			hosting := fmt.Sprintf(`{%q:%d}`, guild, gg.MembershipBitSet(bot))
			signIn := func(intentStr string) *api.Session {
				return e.passwordCall(t, fmt.Sprintf(`{"user_id":%q,"password":"test-password","intents":%q}`, bot, intentStr))
			}
			check := func(when string, session *api.Session, want map[string]string) {
				t.Helper()
				if vars := sessionTestVars(t, session); !maps.Equal(vars, want) {
					t.Errorf("%s: vars %v, want %v", when, vars, want)
				}
			}

			check("signed in, no developer", signIn("global_operator,storage"), map[string]string{"memberships": hosting})
			check("signed in with no intents", signIn(""), map[string]string{"memberships": hosting})
			check("refreshed with no intents", refresh(signIn("").RefreshToken), map[string]string{"memberships": hosting})

			asked := intents.Intent{IsGlobalOperator: true, StorageObjects: true}.String()
			e.rights(t, bot, GroupGlobalDevelopers)
			session := signIn("global_operator,storage")
			check("signed in, a developer", session, map[string]string{"int": asked, "memberships": hosting})
			check("refreshed, a developer", refresh(session.RefreshToken), map[string]string{"int": asked, "memberships": hosting})

			portalTestExec(t, e.db, "DELETE FROM group_edge WHERE source_id = $1 AND destination_id = $2", bot, guild)
			check("refreshed after leaving the guild", refresh(session.RefreshToken), map[string]string{"int": asked, "memberships": "{}"})

			e.rights(t, bot)
			check("refreshed, no developer any more", refresh(session.RefreshToken), map[string]string{"memberships": "{}"})
		})
	}
}

// gameTokenRoutes keeps the route RegisterRuntimeTokenHTTP registers.
type gameTokenRoutes struct {
	runtime.Initializer
	path    string
	handler func(http.ResponseWriter, *http.Request)
}

func (r *gameTokenRoutes) RegisterHttp(path string, handler func(http.ResponseWriter, *http.Request), _ ...string) error {
	r.path, r.handler = path, handler
	return nil
}

// The game gets its tokens from /evr/runtime/token and refreshes them with device/auth/refresh. What they carry, and
// that the web refresh does not take them, is as it was before the rules above.
func TestGameTokens_AreAsBefore(t *testing.T) {
	e := newSessionVarsEnv(t)
	ctx, logger := context.Background(), NewRuntimeGoLogger(loggerForTest(t))
	username, discordID := GenerateString(), fmt.Sprintf("%d", 100_000_000_000_000_000+time.Now().UnixNano()%10_000_000_000_000_000)
	userID, _, _, err := e.nk.AuthenticateEmail(ctx, username+"@example.invalid", "test-password", username, true)
	if err != nil {
		t.Fatal(err)
	}
	portalTestExec(t, e.db, "UPDATE users SET custom_id = $2 WHERE id = $1", userID, discordID)
	e.rights(t, userID, GroupGlobalOperators) // an operator's game token never carried the right

	routes := &gameTokenRoutes{}
	if err := RegisterRuntimeTokenHTTP(logger, e.db, e.nk, routes); err != nil || routes.path != "/evr/runtime/token" {
		t.Fatalf("registered %q: %v", routes.path, err)
	}
	rec := httptest.NewRecorder()
	routes.handler(rec, httptest.NewRequest(http.MethodPost, routes.path,
		strings.NewReader(fmt.Sprintf(`{"discord_id":%q,"password":"test-password"}`, discordID))))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d", routes.path, rec.Code)
	}

	answer := rec.Body.String()
	for i := range 3 {
		var pair struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.Unmarshal([]byte(answer), &pair); err != nil {
			t.Fatal(err)
		}
		for token, want := range map[string]map[string]string{
			pair.AccessToken:  {"did": discordID},
			pair.RefreshToken: {"did": discordID, "refresh": "true"},
		} {
			uid, name, vars, _, _, _, ok := parseToken([]byte(cfg.GetSession().EncryptionKey), token)
			if !ok || uid.String() != userID || name != username || !maps.Equal(vars, want) {
				t.Errorf("round %d: a token of %s (%s), valid %t, with the vars %v, want %v", i, uid, name, ok, vars, want)
			}
		}
		if _, err := e.api.SessionRefresh(ctx, &api.SessionRefreshRequest{Token: pair.RefreshToken}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("round %d: the web refresh answered the game's refresh token with %v, want unauthenticated", i, err)
		}
		if answer, err = DeviceAuthRefreshRpc(ctx, logger, e.db, e.nk, fmt.Sprintf(`{"refresh_token":%q}`, pair.RefreshToken)); err != nil {
			t.Fatalf("round %d: device/auth/refresh: %v", i, err)
		}
	}
}
