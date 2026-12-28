package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// oneUserOnlineRegistry is a session registry in which one user has a session, whichever way it is asked for all of them.
type oneUserOnlineRegistry struct {
	testSessionRegistry
	user uuid.UUID
}

type onlineUserSession struct {
	Session
	user uuid.UUID
}

func (s onlineUserSession) UserID() uuid.UUID { return s.user }

func (r *oneUserOnlineRegistry) Range(fn func(session Session) bool) {
	fn(onlineUserSession{user: r.user})
}

// quitsAfterLeaving is how many early quits a player has on record, first when the place in the match is no longer kept and then
// ten minutes later, after leaving a public arena match this way and not coming back to it.
func quitsAfterLeaving(t *testing.T, reason runtime.PresenceReason, online bool) (charged, atLast int32) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		settings := &ServiceSettingsData{}
		settings.Matchmaking.CrashRecoveryWindowSecs = 60
		withServiceSettings(t, settings)
		nk := newEvrTestNakamaModule()
		ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_NODE, "test-node") //nolint:staticcheck // the runtime's context key is a plain string
		seedEarlyQuitLadder(t, ctx, nk, evr.DefaultEarlyQuitLevels().PenaltyLevels)

		state := reconnectTestState(evr.ModeArenaPublic)
		state.levelLoaded = true
		state.ID.Node = "test-node"
		groupID := uuid.NewV5(uuid.Nil, "group-reconnect")
		state.GroupID = &groupID
		optInGuildToEarlyQuitEnforcement(t, nk, groupID.String())
		leaver, other := reconnectTestPlayer("leaver", evr.TeamBlue), reconnectTestPlayer("who-stays", evr.TeamOrange)
		for _, p := range []*EvrMatchPresence{leaver, other} {
			state.presenceMap[p.GetSessionId()] = p
			state.presenceByEvrID[p.EvrID] = p
			state.joinTimestamps[p.GetSessionId()] = time.Now().Add(-2 * time.Minute)
		}
		state.rebuildCache()
		nk.sessions = &testSessionRegistry{}
		if online {
			nk.sessions = &oneUserOnlineRegistry{user: leaver.UserID}
		}
		quits := func() int32 {
			got := NewEarlyQuitPlayerState()
			if err := StorableRead(ctx, nk, leaver.GetUserId(), got, false); err != nil {
				t.Fatalf("read the player's early quits: %v", err)
			}
			return got.NumEarlyQuits
		}

		m, dispatcher := &EvrMatch{}, &reconnectTestDispatcher{}
		after := m.MatchLeave(ctx, reconnectTestLogger(), nil, nk, dispatcher, 1, state, []runtime.Presence{reconnectTestPresence{leaver, reason}})
		time.Sleep(61 * time.Second)
		m.MatchLoop(ctx, reconnectTestLogger(), nil, nk, dispatcher, 2, after, nil)
		charged = quits()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		atLast = quits()
	})
	return charged, atLast
}

// Who loses the connection and stays away is treated no harder than who leaves on purpose and closes the game: both are
// charged, and both are forgiven once the check finds them offline. Who is still online stays charged, either way.
func TestLostConnection_ALostConnectionIsForgivenAsALeaveIs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason runtime.PresenceReason
		online bool
		want   int32
	}{
		{"left on purpose, offline", runtime.PresenceReasonLeave, false, 0},
		{"lost the connection, offline", runtime.PresenceReasonDisconnect, false, 0},
		{"left on purpose, still online", runtime.PresenceReasonLeave, true, 1},
		{"lost the connection, still online", runtime.PresenceReasonDisconnect, true, 1},
	} {
		charged, atLast := quitsAfterLeaving(t, tc.reason, tc.online)
		if charged != 1 {
			t.Errorf("%s: %d early quits once the place is given up, want 1", tc.name, charged)
		}
		if atLast != tc.want {
			t.Errorf("%s: %d early quits on record ten minutes later, want %d", tc.name, atLast, tc.want)
		}
	}
}
