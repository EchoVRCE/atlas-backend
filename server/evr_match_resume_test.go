package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// A stored match comes back with the players its server still has; a returning login takes its own seat over, and only that.
func TestRunningMatchResume(t *testing.T) {
	entrant := func(n uint64) *EvrMatchPresence {
		return &EvrMatchPresence{
			Node: "old", SessionID: uuid.Must(uuid.NewV4()), LoginSessionID: uuid.Must(uuid.NewV4()), UserID: uuid.Must(uuid.NewV4()),
			EvrID: evr.EvrId{PlatformCode: 4, AccountId: n}, EntrantID: uuid.Must(uuid.NewV4()), RoleAlignment: evr.TeamOrange,
		}
	}
	newLabel := func() *MatchLabel {
		return &MatchLabel{
			GameServer: &GameServerPresence{Features: []string{FeatureResumeMatch}}, presenceMap: map[string]*EvrMatchPresence{},
			joinTimestamps: map[string]time.Time{}, joinTimeMilliseconds: map[string]int64{},
		}
	}
	a, b, gone := entrant(1), entrant(2), entrant(3)
	was := newLabel()
	was.LobbyType, was.Mode, was.Level = PublicLobby, evr.ModeArenaPublic, evr.LevelArena
	require.True(t, was.resumable())
	for _, e := range []*EvrMatchPresence{a, b, gone} {
		was.presenceMap[e.GetSessionId()] = e
	}

	data, err := json.Marshal(was.running())
	require.NoError(t, err)
	stored := &runningMatch{}
	require.NoError(t, json.Unmarshal(data, stored))
	require.Len(t, stored.Entrants, 3)

	state := newLabel()
	state.resumeFrom(stored.only([]uuid.UUID{a.EntrantID, b.EntrantID}))
	require.True(t, state.levelLoaded)
	require.Equal(t, evr.ModeArenaPublic, state.Mode)
	require.Len(t, state.presenceMap, 2)

	back := &EvrMatchPresence{Node: "new", SessionID: uuid.Must(uuid.NewV4()), LoginSessionID: uuid.Must(uuid.NewV4()), UserID: a.UserID, EvrID: a.EvrID}
	thief := *back
	thief.UserID = uuid.Must(uuid.NewV4())
	_, ok := state.resumeEntrant(&thief)
	require.False(t, ok, "another account does not get the seat")
	seat, ok := state.resumeEntrant(back)
	require.True(t, ok)
	require.Equal(t, a.EntrantID, seat.EntrantID)
	require.Equal(t, evr.TeamOrange, seat.RoleAlignment)
	require.Contains(t, state.presenceMap, back.GetSessionId())
	require.NotContains(t, state.presenceMap, a.GetSessionId())
	_, ok = state.resumeEntrant(back)
	require.False(t, ok, "once")

	require.False(t, state.removeResumedEntrant(a.EntrantID), "back: leaves as anybody does")
	require.True(t, state.removeResumedEntrant(b.EntrantID))
	require.Len(t, state.presenceMap, 1)
}
