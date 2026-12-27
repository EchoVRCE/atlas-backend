package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

func runtimeChannelTestHandler() http.HandlerFunc {
	deps := runtimeChannelDeps{
		user: func(r *http.Request) (string, bool) {
			switch r.Header.Get("Authorization") {
			case "Bearer beta":
				return "user-beta", true
			case "Bearer stable":
				return "user-stable", true
			case "Bearer broken":
				return "user-broken", true
			}
			return "", false
		},
		isBeta: func(_ context.Context, userID string) (bool, error) {
			if userID == "user-broken" {
				return false, errors.New("db down")
			}
			return userID == "user-beta", nil
		},
		feed: "https://example.test/devtest/manifest.signed.json",
	}
	return NewRuntimeChannelHTTPHandler(NewRuntimeGoLogger(zap.NewNop()), deps)
}

func getRuntimeChannel(h http.HandlerFunc, method, auth string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, runtimeChannelHTTPPath, nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	h(w, r)
	return w
}

func TestRuntimeChannel_BetaTesterGetsBetaFeed(t *testing.T) {
	w := getRuntimeChannel(runtimeChannelTestHandler(), http.MethodGet, "Bearer beta")
	want := `{"channel":"beta","feed":"https://example.test/devtest/manifest.signed.json"}`
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("channel reply must not be cached")
	}
}

func TestRuntimeChannel_OthersGetStableWithoutFeed(t *testing.T) {
	w := getRuntimeChannel(runtimeChannelTestHandler(), http.MethodGet, "Bearer stable")
	if w.Code != http.StatusOK || w.Body.String() != `{"channel":"stable"}` {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
}

func TestRuntimeChannel_Refusals(t *testing.T) {
	h := runtimeChannelTestHandler()
	cases := []struct {
		name, method, auth string
		want               int
	}{
		{"no token", http.MethodGet, "", http.StatusUnauthorized},
		{"bad token", http.MethodGet, "Bearer nope", http.StatusUnauthorized},
		{"post", http.MethodPost, "Bearer beta", http.StatusMethodNotAllowed},
		{"lookup fails", http.MethodGet, "Bearer broken", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if w := getRuntimeChannel(h, tc.method, tc.auth); w.Code != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, w.Code, tc.want)
		}
	}
}
