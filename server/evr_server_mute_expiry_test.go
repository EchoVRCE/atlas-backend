package server

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A mute that runs out while the player is still in the match is lifted on the game server.
func TestServerMuteExpiryUnmutesLive(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	target := newUserID()
	entrant := e.join(target)
	e.mute(target, 300*time.Millisecond, false)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(true, entrant)}, sentTo(t, e.server))
	time.Sleep(300*time.Millisecond + serverMuteExpiryGrace + 500*time.Millisecond)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(false, entrant)}, sentTo(t, e.server))
}

// The same for a mute applied when the player joined.
func TestServerMuteExpiryUnmutesAfterJoin(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	target := newUserID()
	e.mute(target, 400*time.Millisecond, false)
	entrant := e.join(target)
	muteEntrantsOnJoin(context.Background(), zap.NewNop(), e.nk, e.sessions, e.label, []serverMuteEntrant{{EntrantID: entrant, UserID: target}})
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(true, entrant)}, sentTo(t, e.server))
	time.Sleep(400*time.Millisecond + serverMuteExpiryGrace + 500*time.Millisecond)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(false, entrant)}, sentTo(t, e.server))
}

// A longer mute issued meanwhile is not lifted when the first one would have ended.
func TestServerMuteExpiryKeepsALaterMute(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	target := newUserID()
	e.join(target)
	e.mute(target, 300*time.Millisecond, false)
	e.mute(target, time.Hour, false)
	sentTo(t, e.server)
	time.Sleep(300*time.Millisecond + serverMuteExpiryGrace + 500*time.Millisecond)
	require.Empty(t, sentTo(t, e.server))
	// Even a timer that fires early leaves the mute in force.
	scheduleServerMuteExpiry(zap.NewNop(), e.nk, e.sessions, target, e.groupID.String(), time.Now())
	time.Sleep(serverMuteExpiryGrace + 500*time.Millisecond)
	for _, m := range sentTo(t, e.server) {
		require.True(t, m.(*evr.GameServerMuteEntrants).Muted)
	}
}

// Another player's mute has its own timer.
func TestServerMuteExpiryIsPerPlayer(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	short, long := newUserID(), newUserID()
	shortEntrant := e.join(short)
	e.mute(short, 300*time.Millisecond, false)
	e.nk.presences[e.matchID][uuid.Must(uuid.NewV4()).String()] = &EvrMatchPresence{UserID: uuid.FromStringOrNil(long), EntrantID: uuid.Must(uuid.NewV4())}
	e.nk.inMatch[long] = e.matchID
	e.mute(long, time.Hour, false)
	sentTo(t, e.server)
	time.Sleep(300*time.Millisecond + serverMuteExpiryGrace + 500*time.Millisecond)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(false, shortEntrant)}, sentTo(t, e.server))
}
