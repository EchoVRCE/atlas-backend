package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// discordTestNK is a server with these matches, and with this answer when the bot asks for its own account.
type discordTestNK struct {
	*occTestNakamaModule
	matches   []*api.Match
	botID     string
	signInErr error
}

func (n *discordTestNK) AuthenticateCustom(context.Context, string, string, bool) (string, string, bool, error) {
	return n.botID, "the-bot", false, n.signInErr
}

func (n *discordTestNK) MatchList(context.Context, int, bool, string, *int, *int, string) ([]*api.Match, error) {
	return n.matches, nil
}

// discordTestGateway is a Discord with one bot in it: it lets the bot in, sends it events, and keeps what the bot answers.
type discordTestGateway struct {
	bot     *DiscordAppBot
	logs    *observer.ObservedLogs
	url     string
	events  chan string // the next events for the bot
	answers chan []byte // the bodies of its interaction answers and of its messages
}

// RoundTrip is Discord's HTTP API.
func (g *discordTestGateway) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := "{}"
	switch path := r.URL.Path; {
	case strings.HasSuffix(path, "/gateway"):
		b, _ := json.Marshal(map[string]string{"url": g.url})
		answer = string(b)
	case strings.HasSuffix(path, "/commands"):
		answer = "[]"
	case strings.HasSuffix(path, "/callback"), strings.Contains(path, "/messages"):
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		g.answers <- body
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
		Body: io.NopCloser(strings.NewReader(answer))}, nil
}

// newDiscordTestGateway starts the bot as the server does and waits until it is ready.
func newDiscordTestGateway(t *testing.T, nk *discordTestNK) *discordTestGateway {
	t.Helper()
	g := &discordTestGateway{events: make(chan string, 8), answers: make(chan []byte, 8)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"op":10,"d":{"heartbeat_interval":600000}}`)); err != nil {
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil { // the bot's identify
			return
		}
		go func() { // its heartbeats
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		g.events <- `{"op":0,"s":1,"t":"READY","d":{"v":9,"session_id":"s","guilds":[],"user":{"id":"100000000000000001","username":"the-bot"},"application":{"id":"100000000000000001"}}}`
		for event := range g.events {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
				return
			}
		}
	}))
	g.url = "ws" + strings.TrimPrefix(server.URL, "http") + "/"

	dg, err := discordgo.New("Bot test")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: g}
	dg.ShouldReconnectOnError = false
	core, logs := observer.New(zapcore.InfoLevel)
	g.logs = logs
	ctx, cancel := context.WithCancel(context.Background())
	discordLogger := discordgo.Logger
	g.bot, err = NewDiscordAppBot(ctx, NewRuntimeGoLogger(zap.New(core)), nk, nil, nil, nil, nil,
		&DiscordIntegrator{idcache: &MapOf[string, string]{}}, nil, dg, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = dg.Close()
		cancel()
		g.bot.sessionsManager.Stop()
		close(g.events)
		server.Close()
		discordgo.Logger = discordLogger
	})
	require.NoError(t, dg.Open())
	require.Eventually(t, func() bool { return logs.FilterMessage("Bot ready").Len() == 1 }, 10*time.Second, 10*time.Millisecond)
	return g
}
