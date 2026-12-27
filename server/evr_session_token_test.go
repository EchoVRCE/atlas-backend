package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/socialauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// matchmakerTestToken has a matchmaker match two tickets and returns the token it sends to the matched sessions.
func matchmakerTestToken(t *testing.T) string {
	t.Helper()
	tokens := make(chan string, 8)
	mm, cleanup, err := createTestMatchmaker(t, loggerForTest(t), true, func(_ []*PresenceID, envelope *rtapi.Envelope) {
		tokens <- envelope.GetMatchmakerMatched().GetToken()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	for range 2 {
		sessionID := uuid.Must(uuid.NewV4())
		presences := []*MatchmakerPresence{{UserId: GenerateString(), SessionId: sessionID.String(), Username: "a", Node: "node", SessionID: sessionID}}
		if _, _, err := mm.Add(context.Background(), presences, sessionID.String(), "", "*", 2, 2, 1, map[string]string{}, map[string]float64{}); err != nil {
			t.Fatal(err)
		}
	}
	mm.Process()
	select {
	case token := <-tokens:
		return token
	case <-time.After(10 * time.Second):
		t.Fatal("the matchmaker sent no token")
		return ""
	}
}

// namelessTokens are tokens rightly signed with the session key that name no user, or the system user (the zero ID).
func namelessTokens(t *testing.T, e *sessionVarsEnv) map[string]string {
	t.Helper()
	key, exp := cfg.GetSession().EncryptionKey, time.Now().Add(time.Minute).Unix()
	tokens := map[string]string{
		"the matchmaker's":            matchmakerTestToken(t),
		"a developer application's":   NewDeveloperApplicationToken(DeveloperApplication{ID: uuid.Must(uuid.NewV4()), TokenIssuedAt: time.Now()}, key),
		"an impersonated system user": "",
	}
	for name, claims := range map[string]jwt.MapClaims{
		"no user ID":                      {"tid": "id", "exp": exp},
		"an empty user ID":                {"tid": "id", "exp": exp, "uid": ""},
		"a user ID that is no UUID":       {"tid": "id", "exp": exp, "uid": "player"},
		"the zero user ID":                {"tid": "id", "exp": exp, "uid": uuid.Nil.String()},
		"the zero user ID without dashes": {"tid": "id", "exp": exp, "uid": strings.Repeat("0", 32)},
	} {
		token, err := generateJWTToken(key, claims)
		if err != nil {
			t.Fatal(err)
		}
		tokens[name] = token
	}

	// A global developer can ask for a session of any account that exists, and the system user has a row.
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, portalTestUser(t, e.db)) //nolint:staticcheck
	out, err := ImpersonateRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), e.db, e.nk, fmt.Sprintf(`{"user_id":%q}`, uuid.Nil))
	if err != nil {
		delete(tokens, "an impersonated system user") // refused at the source would do as well
		return tokens
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatal(err)
	}
	for k, v := range answer {
		if s, _ := v.(string); strings.Contains(strings.ToLower(k), "token") && strings.Count(s, ".") == 2 {
			tokens["an impersonated system user"] = s
		}
	}
	if tokens["an impersonated system user"] == "" {
		t.Fatalf("no token in the answer of admin/impersonate")
	}
	return tokens
}

// A rightly signed token that names no user is refused wherever a session is asked for. It used to be the system user's
// session, who may read and write every player's storage.
func TestSessionToken_ThatNamesNoUserIsNoSession(t *testing.T) {
	e := newSessionVarsEnv(t)
	victim, player := portalTestUser(t, e.db), portalTestUser(t, e.db)
	portalTestObject(t, e.db, socialauth.StorageCollectionSocialAuth, socialauth.StorageKeyDiscordToken, victim, map[string]string{"access_token": "the-victims"})
	playerToken := e.webSignIn(t, player).Token

	apiServer, _ := NewAPIServer(t, &Runtime{
		rpcFunctions: map[string]RuntimeRpcFunction{
			"whoami": func(_ context.Context, _, _ map[string][]string, userID, _ string, _ map[string]string, _ int64, _, _, _, _, _ string) (string, error, codes.Code) {
				return fmt.Sprintf(`{"user_id":%q}`, userID), nil, codes.OK
			}},
		beforeReqFunctions: &RuntimeBeforeReqFunctions{}, afterReqFunctions: &RuntimeAfterReqFunctions{},
	})
	defer func() { _ = apiServer.db.Close() }()
	defer apiServer.Stop()

	request := func(method, path, token, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", cfg.GetSocket().Port, path), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// The gateway's own connection to the gRPC server can be refused once at the start; it tries again after a second.
	for i := 0; i < 100; i++ {
		if code, _ := request(http.MethodGet, "/healthcheck", "", ""); code == http.StatusOK {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	readVictims := fmt.Sprintf(`{"object_ids":[{"collection":%q,"key":%q,"user_id":%q}]}`,
		socialauth.StorageCollectionSocialAuth, socialauth.StorageKeyDiscordToken, victim)
	// The socket routes answer a plain GET with 401 when the token is refused, and with 400 when it is let in, because then
	// the request turns out to be no websocket handshake.
	sockets := []string{"/ws?format=json", "/ws?format=protobuf", "/ws?format=evr", "/ws/nevr?x=1"}
	intercept := func(method, token string) error {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token))
		_, err := securityInterceptorFunc(logger, cfg, e.nk.sessionCache, ctx, &api.Rpc{}, &grpc.UnaryServerInfo{FullMethod: method})
		return err
	}
	bearer := func(token string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		return r
	}
	developerAPI := NewAppAPIAcceptor(context.Background(), NewRuntimeGoLogger(loggerForTest(t)), e.db, e.nk, nil)

	for name, token := range namelessTokens(t, e) {
		if userID, _, _, _, _, _, ok := parseToken([]byte(cfg.GetSession().EncryptionKey), token); ok {
			t.Errorf("%s: a valid token of user %s", name, userID)
		}
		if code, body := request(http.MethodPost, "/v2/storage", token, readVictims); code != http.StatusUnauthorized || strings.Contains(body, "the-victims") {
			t.Errorf("%s: POST /v2/storage for another player's private object: %d %s", name, code, body)
		}
		if code, body := request(http.MethodPost, "/v2/rpc/whoami?unwrap", token, ""); code != http.StatusUnauthorized {
			t.Errorf("%s: an RPC over HTTP: %d %s", name, code, body)
		}
		for _, method := range []string{"/nakama.api.Nakama/RpcFunc", "/nakama.api.Nakama/ReadStorageObjects"} {
			if err := intercept(method, token); status.Code(err) != codes.Unauthenticated {
				t.Errorf("%s: gRPC %s: %v", name, method, err)
			}
		}
		for _, path := range sockets {
			if code, _ := request(http.MethodGet, path+"&token="+token, "", ""); code != http.StatusUnauthorized {
				t.Errorf("%s: %s with the token in the query: %d", name, path, code)
			}
			if code, _ := request(http.MethodGet, path, token, ""); code != http.StatusUnauthorized {
				t.Errorf("%s: %s with the token in the header: %d", name, path, code)
			}
		}
		if userID, ok := (nkCDNAuth{signingKey: []byte(cfg.GetSession().EncryptionKey)}).User(bearer(token)); ok {
			t.Errorf("%s: the asset routes took it for user %s", name, userID)
		}
		rec := httptest.NewRecorder()
		if developerAPI(rec, bearer(token)); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: the developer API: %d", name, rec.Code)
		}
	}
	for name, claims := range map[string]jwt.MapClaims{"no user ID": {"exp": time.Now().Add(time.Minute).Unix()},
		"the zero user ID": {"uid": uuid.Nil.String(), "exp": time.Now().Add(time.Minute).Unix()}} {
		token, _ := generateJWTToken(cfg.GetSession().RefreshEncryptionKey, claims)
		if _, err := e.api.SessionRefresh(context.Background(), &api.SessionRefreshRequest{Token: token}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("a refresh token with %s: %v", name, err)
		}
	}

	// A player's session is what it was.
	if code, body := request(http.MethodPost, "/v2/storage", playerToken, readVictims); code != http.StatusOK || strings.Contains(body, "the-victims") {
		t.Errorf("a player: POST /v2/storage: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, "/v2/rpc/whoami?unwrap", playerToken, ""); code != http.StatusOK || !strings.Contains(body, player) {
		t.Errorf("a player: an RPC over HTTP: %d %s", code, body)
	}
	for _, method := range []string{"/nakama.api.Nakama/RpcFunc", "/nakama.api.Nakama/ReadStorageObjects"} {
		if err := intercept(method, playerToken); err != nil {
			t.Errorf("a player: gRPC %s: %v", method, err)
		}
	}
	for _, path := range sockets {
		if code, _ := request(http.MethodGet, path+"&token="+playerToken, "", ""); code != http.StatusBadRequest {
			t.Errorf("a player: %s: %d, want the token let in", path, code)
		}
	}
	if userID, ok := (nkCDNAuth{signingKey: []byte(cfg.GetSession().EncryptionKey)}).User(bearer(playerToken)); !ok || userID != player {
		t.Errorf("a player: the asset routes took the token for user %q", userID)
	}

	// Callers that have no user and are let in by another key: the game's socket and a game server's by the server key, an
	// RPC by the HTTP key. The developer API takes a session that carries an application.
	for _, path := range []string{"/ws?format=evr", "/ws/nevr?x=1"} {
		if code, _ := request(http.MethodGet, path+"&token="+cfg.GetSocket().ServerKey, "", ""); code != http.StatusBadRequest {
			t.Errorf("the server key on %s: %d, want it let in", path, code)
		}
	}
	if code, body := request(http.MethodPost, "/v2/rpc/whoami?unwrap&http_key="+cfg.GetRuntime().HTTPKey, "", ""); code != http.StatusOK || body != `{"user_id":""}` {
		t.Errorf("an RPC with the HTTP key: %d %s", code, body)
	}
	appToken, _, err := e.nk.AuthenticateTokenGenerate(player, player, time.Now().Add(time.Minute).Unix(), map[string]string{DEVAPP_CTX_APP_ID: GenerateString()})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if developerAPI(rec, bearer(appToken)); rec.Code != http.StatusOK {
		t.Errorf("the developer API with a player's application session: %d", rec.Code)
	}
}

// The matchmaker's token is for joining the match it names, and still does that.
func TestMatchmakerToken_JoinsItsMatch(t *testing.T) {
	token := matchmakerTestToken(t)
	claims := jwt.MapClaims{}
	if err := parseJWTToken(cfg.GetSession().EncryptionKey, token, &claims); err != nil {
		t.Fatal(err)
	}
	if _, named := claims["uid"]; named || claims["mid"] == "" {
		t.Fatalf("precondition: the matchmaker's token has the claims %v", claims)
	}

	session := &DummySession{uid: uuid.Must(uuid.NewV4())}
	p := &Pipeline{config: cfg, tracker: &testTracker{}}
	joined, out := p.matchJoin(logger, session, &rtapi.Envelope{Message: &rtapi.Envelope_MatchJoin{MatchJoin: &rtapi.MatchJoin{Id: &rtapi.MatchJoin_Token{Token: token}}}})
	if !joined || out.GetMatch().GetMatchId() != claims["mid"] || out.GetMatch().GetSelf().GetUserId() != session.uid.String() {
		t.Errorf("joined %t, answer %v, want the match %v", joined, out, claims["mid"])
	}
}
