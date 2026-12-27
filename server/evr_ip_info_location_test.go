package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

func TestLocationLookupIPKeepsPublicAndReplacesPrivate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","query":"203.0.113.7"}`))
	}))
	defer srv.Close()
	saved := ownIPURL
	ownIPURL = srv.URL
	defer func() { ownIPURL = saved }()
	ownIP.Lock()
	ownIP.ip, ownIP.retryAt = "", ownIP.retryAt.AddDate(-1, 0, 0)
	ownIP.Unlock()

	p := &EvrPipeline{}
	ctx, log := context.Background(), zap.NewNop()
	if got := p.locationLookupIP(ctx, log, net.ParseIP("198.51.100.9")); got != "198.51.100.9" {
		t.Fatalf("public address replaced: %s", got)
	}
	for _, private := range []string{"192.168.1.157", "127.0.0.1", "10.0.0.2", "100.64.1.1"} {
		if got := p.locationLookupIP(ctx, log, net.ParseIP(private)); got != "203.0.113.7" {
			t.Fatalf("%s: got %s, want Atlas's public address", private, got)
		}
	}
}
