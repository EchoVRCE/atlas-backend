package server

import (
	"context"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// Forgiving a quit may shorten the lockout that runs, and never starts one or makes it longer. The older quits' lockouts
// were over before the match that was quit, or the player could not have been in it.
func TestForgivenQuit_AForgivenQuitStartsNoLockout(t *testing.T) {
	logger := NewRuntimeGoLogger(loggerForTest(t))
	withServiceSettings(t, &ServiceSettingsData{})
	for _, tc := range []struct {
		name            string
		quits, level    int32
		left            time.Duration // of the lockout when the quit is forgiven, five minutes after it
		moderator       bool          // the lockout is a moderator's
		wantLevel       int32
		atLeast, atMost time.Duration // of the lockout after it
	}{
		{"4 quits: the 2 minutes are over", 4, 1, -3 * time.Minute, false, 1, 0, 0},
		{"7 quits: the 5 minutes are over", 7, 2, 0, false, 2, 0, 0},
		{"11 quits: 10 of the 15 minutes are left", 11, 3, 10 * time.Minute, false, 2, 0, 5 * time.Minute},
		{"12 quits: 10 of the 15 minutes are left", 12, 3, 10 * time.Minute, false, 3, 0, 10 * time.Minute},
		{"4 quits and an hour from a moderator", 4, 2, time.Hour, true, 2, 59 * time.Minute, time.Hour},
	} {
		nk := newEvrTestNakamaModule()
		ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_NODE, "test-node") //nolint:staticcheck // the runtime's context key is a plain string
		seedEarlyQuitLadder(t, ctx, nk, evr.DefaultEarlyQuitLevels().PenaltyLevels)
		player := uuid.Must(uuid.NewV4()).String()
		state := NewEarlyQuitPlayerState()
		state.NumEarlyQuits, state.NumSteadyEarlyQuits = tc.quits, tc.quits
		if tc.moderator {
			state.ApplyModeratorPenalty(tc.level, int32(tc.left/time.Second))
		} else {
			state.PenaltyLevel, state.PenaltyTimestamp = tc.level, time.Now().Add(tc.left).Unix()
		}
		if err := StorableWrite(ctx, nk, player, state); err != nil {
			t.Fatal(err)
		}

		CheckAndStrikeEarlyQuitIfLoggedOut(ctx, logger, nk, nil, &testSessionRegistry{}, player, uuid.Must(uuid.NewV4()).String(), 0)

		got := NewEarlyQuitPlayerState()
		if err := StorableRead(ctx, nk, player, got, false); err != nil {
			t.Fatal(err)
		}
		if got.NumEarlyQuits != tc.quits-1 || got.PenaltyLevel != tc.wantLevel {
			t.Errorf("%s: %d quits at level %d after it, want %d at level %d", tc.name, got.NumEarlyQuits, got.PenaltyLevel, tc.quits-1, tc.wantLevel)
		}
		left := time.Duration(0)
		if got.IsPenaltyActive() {
			left = time.Until(time.Unix(got.PenaltyTimestamp, 0))
		}
		if left < tc.atLeast || left > tc.atMost {
			t.Errorf("%s: a lockout of %v after it, want %v to %v", tc.name, left.Round(time.Second), tc.atLeast, tc.atMost)
		}
	}
}
