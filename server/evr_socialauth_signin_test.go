package server

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/internal/intents"
	"github.com/heroiclabs/nakama/v3/server/socialauth"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeDiscord answers the two requests of a Discord sign-in (the code for a token, whose token it is) with no network.
type fakeDiscord struct{ id, username string }

func (d fakeDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	var body string
	switch {
	case strings.HasSuffix(r.URL.Path, "/oauth2/token"):
		body = `{"access_token":"test","token_type":"Bearer","expires_in":3600}`
	case strings.HasSuffix(r.URL.Path, "/users/@me"):
		body = fmt.Sprintf(`{"id":%q,"username":%q}`, d.id, d.username)
	default:
		return nil, fmt.Errorf("unexpected request to %s", r.URL)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// newDiscordSignInEnv is a sessionVarsEnv whose AuthenticateCustom runs the registered hook.
func newDiscordSignInEnv(t *testing.T) *sessionVarsEnv {
	t.Helper()
	e := newSessionVarsEnv(t)
	e.nk.storageIndex, e.nk.metrics, e.api.metrics = storageIdx, metrics, metrics
	e.api.runtime.beforeReqFunctions.beforeAuthenticateCustomFunction = func(ctx context.Context, logger *zap.Logger, _, _ string, _ map[string]string, _ int64, _, _ string, in *api.AuthenticateCustomRequest) (*api.AuthenticateCustomRequest, error, codes.Code) {
		ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_ENV, map[string]string{"DISCORD_CLIENT_ID": "test", "DISCORD_CLIENT_SECRET": "test"}) //nolint:staticcheck
		out, err := socialauth.BeforeAuthenticateCustom(ctx, NewRuntimeGoLogger(logger), e.db, e.nk, in)
		if err != nil {
			return nil, err, codes.Internal
		}
		return out, nil, codes.OK
	}
	return e
}

// discordSignIn signs in at POST /v2/account/authenticate/custom as this Discord user.
func (e *sessionVarsEnv) discordSignIn(discordID, discordName string) (*api.Session, error) {
	before := http.DefaultTransport
	http.DefaultTransport = fakeDiscord{id: discordID, username: discordName}
	defer func() { http.DefaultTransport = before }()
	ctx := context.WithValue(context.Background(), ctxFullMethodKey{}, "/nakama.api.Nakama/AuthenticateCustom")
	return e.api.AuthenticateCustom(ctx, &api.AuthenticateCustomRequest{Account: &api.AccountCustom{Id: socialauth.DiscordAuthPrefix + "code"}})
}

// discordTokensOf counts the Discord tokens kept in this account's storage.
func (e *sessionVarsEnv) discordTokensOf(t *testing.T, userID string) (n int) {
	t.Helper()
	if err := e.db.QueryRow("SELECT count(*) FROM storage WHERE collection = $1 AND user_id = $2", socialauth.StorageCollectionSocialAuth, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A sign-in gets the rights of the account linked to its Discord ID, whatever its Discord name is.
func TestDiscordSignIn_RightsAreTheLinkedAccounts(t *testing.T) {
	e := newDiscordSignInEnv(t)
	base := 100_000_000_000_000_000 + time.Now().UnixNano()%10_000_000_000_000_000
	account := func(n int64) (userID, discordID, name string) {
		userID, discordID = uuid.Must(uuid.NewV4()).String(), fmt.Sprint(base+n)
		name = "name-of-" + discordID
		portalTestExec(t, e.db, "INSERT INTO users (id, username, custom_id) VALUES ($1, $2, $3)", userID, name, discordID)
		return userID, discordID, name
	}
	operator, operatorDiscordID, operatorName := account(1)
	player, playerDiscordID, _ := account(2)
	e.rights(t, operator, GroupGlobalOperators)
	operatorVars := map[string]string{"int": intents.Intent{IsGlobalOperator: true}.String()}

	for _, tc := range []struct {
		name, discordID, discordName string
		wantUser                     string
		wantVars                     map[string]string
	}{
		{"a player who took the operator's Discord name", playerDiscordID, operatorName, player, nil},
		{"the operator under a new Discord name", operatorDiscordID, "renamed-" + operatorName, operator, operatorVars},
		{"the operator under the old name", operatorDiscordID, operatorName, operator, operatorVars},
	} {
		portalTestExec(t, e.db, "DELETE FROM storage WHERE collection = $1 AND user_id IN ($2, $3)", socialauth.StorageCollectionSocialAuth, operator, player)
		session, err := e.discordSignIn(tc.discordID, tc.discordName)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if uid, err := UserIDFromSession(session); err != nil || uid.String() != tc.wantUser {
			t.Errorf("%s: signed in as %s (%v), want %s", tc.name, uid, err, tc.wantUser)
		}
		if vars := sessionTestVars(t, session); !maps.Equal(vars, tc.wantVars) {
			t.Errorf("%s: session vars %v, want %v", tc.name, vars, tc.wantVars)
		}
		for _, userID := range []string{operator, player} {
			want := 0
			if userID == tc.wantUser {
				want = 1
			}
			if n := e.discordTokensOf(t, userID); n != want {
				t.Errorf("%s: %d Discord tokens kept for %s, want %d", tc.name, n, userID, want)
			}
		}
	}

	// Somebody with no account yet: the taken name is refused as before, and leaves nothing with the operator; a free one
	// makes an account with no rights.
	portalTestExec(t, e.db, "DELETE FROM storage WHERE collection = $1 AND user_id = $2", socialauth.StorageCollectionSocialAuth, operator)
	if session, err := e.discordSignIn(fmt.Sprint(base+3), operatorName); status.Code(err) != codes.AlreadyExists || session != nil {
		t.Errorf("a new player with the operator's name: %v, want the taken name refused", err)
	}
	if n := e.discordTokensOf(t, operator); n != 0 {
		t.Errorf("a new player's Discord token was kept with the operator's account")
	}
	session, err := e.discordSignIn(fmt.Sprint(base+4), fmt.Sprint("name-of-", base+4))
	if err != nil || !session.Created {
		t.Fatalf("a new player: %v", err)
	}
	if vars := sessionTestVars(t, session); len(vars) != 0 {
		t.Errorf("a new player: session vars %v, want none", vars)
	}
}
