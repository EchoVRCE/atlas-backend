package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// sessionsChannelNK keeps the stored list of session messages and knows which matches are running.
type sessionsChannelNK struct {
	*occTestNakamaModule
	running  map[string]*MatchLabel
	searches int
}

func (n *sessionsChannelNK) MatchList(_ context.Context, _ int, _ bool, _ string, _, _ *int, query string) ([]*api.Match, error) {
	n.searches++
	for id, label := range n.running {
		if query == "+label.id:"+Query.EscapeIndexValue(id) {
			return []*api.Match{{MatchId: id, Label: wrapperspb.String(label.GetLabel())}}, nil
		}
	}
	return nil, nil
}

// recordingDiscord takes every message and every edit, and keeps what was asked of it.
type recordingDiscord struct{ requests []string }

func (d *recordingDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	_, path, _ := strings.Cut(r.URL.Path, "/channels/")
	d.requests = append(d.requests, r.Method+" "+path)
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
		Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"%d"}`, len(d.requests)))),
	}, nil
}

// sessionsChannelRig is a manager whose guild and whose service both have a sessions channel.
type sessionsChannelRig struct {
	manager *SessionsChannelManager
	nk      *sessionsChannelNK
	discord *recordingDiscord
	guild   *GuildGroup
}

func newSessionsChannelRig(t *testing.T) *sessionsChannelRig {
	t.Helper()
	withServiceSettings(t, &ServiceSettingsData{ServiceSessionsChannelID: "service-channel"})
	r := &sessionsChannelRig{
		nk:      &sessionsChannelNK{occTestNakamaModule: newOCCTestNakamaModule(), running: map[string]*MatchLabel{}},
		discord: &recordingDiscord{},
		guild: &GuildGroup{
			Group:         &api.Group{Id: uuid.Must(uuid.NewV4()).String()},
			GroupMetadata: GroupMetadata{GuildID: "guild", SessionsChannelID: "guild-channel"},
		},
	}
	dg, err := discordgo.New("Bot test")
	require.NoError(t, err)
	dg.Client = &http.Client{Transport: r.discord}
	r.manager = &SessionsChannelManager{
		ctx: context.Background(), logger: NewRuntimeGoLogger(zap.NewNop()), nk: r.nk, dg: dg,
		activeMessages: map[string]*SessionMessageTracker{}, stopCh: make(chan struct{}),
	}
	previousBot := globalAppBot.Load()
	t.Cleanup(func() { globalAppBot.Store(previousBot) })
	globalAppBot.Store(&DiscordAppBot{
		sessionsManager:    r.manager,
		guildGroupRegistry: &GuildGroupRegistry{guildGroups: atomic.NewPointer(&map[string]*GuildGroup{r.guild.ID().String(): r.guild})},
	})
	return r
}

// post announces a new match in both channels, as LobbyCreate does, and returns its id.
func (r *sessionsChannelRig) post(t *testing.T) string {
	t.Helper()
	groupID := r.guild.ID()
	label := &MatchLabel{
		ID: MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "node"}, GroupID: &groupID, StartTime: time.Now(),
		Mode: evr.ModeArenaPrivate, LobbyType: PrivateLobby, GameServer: &GameServerPresence{},
	}
	r.nk.running[label.ID.String()] = label
	require.NoError(t, r.manager.PostSessionMessage(label, r.guild))
	return label.ID.String()
}

// requireTracked checks which messages the manager keeps up to date, in memory and in its stored list.
func (r *sessionsChannelRig) requireTracked(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	require.Equal(t, want, slices.Sorted(maps.Keys(r.manager.activeMessages)))
	stored := map[string]*SessionMessageTracker{}
	object := r.nk.objects[occStorageKey("", "discord", RedisSessionMessagesKey)]
	require.NoError(t, json.Unmarshal([]byte(object.GetValue()), &stored))
	require.Equal(t, want, slices.Sorted(maps.Keys(stored)))
}

// A pass of the periodic update forgets a match that is gone, with its message in the guild's channel and the one in the
// service's. The latter used to stay for ever, also across a restart, and to cost a search and a write of the whole list in
// every pass. The messages of a match that is still open are edited as before.
func TestSessionsChannelForgetsMatchesThatAreGone(t *testing.T) {
	r := newSessionsChannelRig(t)
	earlier := uuid.Must(uuid.NewV4()).String() + ".node" // of a run of the service before this one
	r.nk.seedObject("", "discord", RedisSessionMessagesKey, fmt.Sprintf(
		`{"%[1]s_service":{"session_id":"%[1]s","message_id":"9","channel_id":"service-channel","guild_id":"service"}}`, earlier))
	r.manager.loadTrackedMessages()
	open, gone := r.post(t), r.post(t)
	delete(r.nk.running, gone)
	r.requireTracked(t, open, open+"_service", gone, gone+"_service", earlier+"_service")

	r.discord.requests = nil
	r.manager.updateSessionMessages()
	r.requireTracked(t, open, open+"_service")
	edits := []string{"PATCH guild-channel/messages/1", "PATCH service-channel/messages/2"}
	require.ElementsMatch(t, edits, r.discord.requests)

	// The next pass costs a search for each message of an open match and writes nothing.
	r.discord.requests, r.nk.searches, r.nk.writeAttempts = nil, 0, 0
	r.manager.updateSessionMessages()
	require.ElementsMatch(t, edits, r.discord.requests)
	require.Equal(t, 2, r.nk.searches)
	require.Zero(t, r.nk.writeAttempts)
}

// A match that terminates is forgotten at once, and the manager goes on. The removal used to hang on its own lock, and with
// it every later update, every later termination and every lobby announced after it.
func TestSessionsChannelForgetsAMatchThatTerminates(t *testing.T) {
	r := newSessionsChannelRig(t)
	open, ended := r.post(t), r.post(t)
	delete(r.nk.running, ended)

	done := make(chan struct{})
	go func() {
		defer close(done)
		processMatchTerminationTask(matchTerminationTask{
			logger: NewRuntimeGoLogger(zap.NewNop()), nk: r.nk, stateSnapshot: &MatchLabel{}, matchID: ended, labelAlreadyStored: true,
		})
		r.manager.updateSessionMessages()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the removal hangs")
	}
	r.requireTracked(t, open, open+"_service")
}

// The first pass after a create can meet the label the match had as a parked game server, which has no group: the index
// that a match list reads is up to a second behind. That used to be a panic in the pass, and the end of the server. The
// pass leaves the messages as they are, and the next one edits them.
func TestSessionsChannelPassMeetsAParkedLabel(t *testing.T) {
	r := newSessionsChannelRig(t)
	id := r.post(t)
	label := r.nk.running[id]
	r.nk.running[id] = &MatchLabel{ID: label.ID, LobbyType: UnassignedLobby, Mode: evr.ModeUnloaded, Level: evr.LevelUnloaded, GameServer: &GameServerPresence{}}
	r.discord.requests = nil

	bot := globalAppBot.Load()
	for name, bot := range map[string]*DiscordAppBot{"with the bot": bot, "before there is a bot": nil} {
		globalAppBot.Store(bot)
		for key, tracker := range r.manager.activeMessages {
			var err error
			require.NotPanics(t, func() { err = r.manager.updateSessionMessage(tracker) }, "%s: %s", name, key)
			require.ErrorContains(t, err, "guild group not found", name)
		}
	}
	globalAppBot.Store(bot)
	r.manager.updateSessionMessages()
	require.Empty(t, r.discord.requests)
	r.requireTracked(t, id, id+"_service")

	r.nk.running[id] = label
	r.manager.updateSessionMessages()
	require.ElementsMatch(t, []string{"PATCH guild-channel/messages/1", "PATCH service-channel/messages/2"}, r.discord.requests)
}

// Whatever a pass panics on, the server and the next pass go on, and the log says what it was.
func TestSessionsChannelPassThatPanicsIsTheOnlyOneLost(t *testing.T) {
	r := newSessionsChannelRig(t)
	core, logs := observer.New(zapcore.ErrorLevel)
	r.manager.logger = NewRuntimeGoLogger(zap.New(core))
	id := r.post(t)
	r.discord.requests = nil

	dg := r.manager.dg
	r.manager.dg = nil // a session that is not there: the edit panics
	require.NotPanics(t, r.manager.updateSessionMessages)
	lost := logs.FilterMessage("Panic recovered while updating session messages").All()
	require.Len(t, lost, 1)
	require.Contains(t, lost[0].ContextMap()["stack"], "updateSessionMessage")
	r.requireTracked(t, id, id+"_service")

	r.manager.dg = dg
	r.manager.updateSessionMessages()
	require.Len(t, r.discord.requests, 2)
}
