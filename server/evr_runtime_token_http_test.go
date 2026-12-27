package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func runtimeTokenTestHandler(limiter *deviceAuthRateLimiter) http.HandlerFunc {
	check := func(_ context.Context, discordID, password string) (string, string, error) {
		if discordID == "800000000000000001" && password == "right-password" {
			return "user-1", "player", nil
		}
		return "", "", errRuntimeTokenDenied
	}
	mint := func(userID, username, discordID string) (string, error) {
		return `{"access_token":"t-` + userID + `"}`, nil
	}
	byLogin := func(context.Context, string) (string, string, string, error) {
		return "", "", "", errRuntimeTokenDenied
	}
	return NewRuntimeTokenHTTPHandler(NewRuntimeGoLogger(zap.NewNop()), limiter, check, mint, byLogin, mint)
}

func postRuntimeToken(h http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(method, runtimeTokenHTTPPath, strings.NewReader(body)))
	return w
}

func TestRuntimeToken_RightPasswordGetsTokens(t *testing.T) {
	h := runtimeTokenTestHandler(newDeviceAuthRateLimiter(10, time.Minute))
	w := postRuntimeToken(h, http.MethodPost, `{"discord_id":"800000000000000001","password":"right-password"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"t-user-1"`) {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token reply must not be cached")
	}
}

func TestRuntimeToken_Refusals(t *testing.T) {
	h := runtimeTokenTestHandler(newDeviceAuthRateLimiter(10, time.Minute))
	cases := []struct {
		name, method, body string
		want               int
	}{
		{"wrong password", http.MethodPost, `{"discord_id":"800000000000000001","password":"nope"}`, http.StatusUnauthorized},
		{"unknown account", http.MethodPost, `{"discord_id":"800000000000000002","password":"right-password"}`, http.StatusUnauthorized},
		{"not a discord id", http.MethodPost, `{"discord_id":"abc","password":"right-password"}`, http.StatusBadRequest},
		{"no password", http.MethodPost, `{"discord_id":"800000000000000001"}`, http.StatusBadRequest},
		{"not json", http.MethodPost, `discord_id=1`, http.StatusBadRequest},
		{"get", http.MethodGet, ``, http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		if w := postRuntimeToken(h, tc.method, tc.body); w.Code != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, w.Code, tc.want)
		}
	}
}

func TestRuntimeToken_WrongPasswordsAreLimited(t *testing.T) {
	h := runtimeTokenTestHandler(newDeviceAuthRateLimiter(2, time.Minute))
	for i := 0; i < 2; i++ {
		postRuntimeToken(h, http.MethodPost, `{"discord_id":"800000000000000001","password":"nope"}`)
	}
	w := postRuntimeToken(h, http.MethodPost, `{"discord_id":"800000000000000001","password":"right-password"}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429 after the limit", w.Code)
	}
}
