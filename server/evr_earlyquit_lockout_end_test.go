package server

import (
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// The client's FIND MATCH bar handles every join error but "access denied", which codes 11-13 raise.
func TestModeratorLockoutError_CodeTheQueueBarHandles(t *testing.T) {
	msg := LobbySessionFailureFromError(evr.ModeArenaPublic, uuid.Nil, moderatorLockoutError(5*time.Minute))
	f, ok := msg.(*evr.LobbySessionFailurev4)
	if !ok {
		t.Fatalf("got %T", msg)
	}
	switch f.ErrorCode {
	case evr.LobbySessionFailure_BannedFromLobbyGroup, evr.LobbySessionFailure_KickedFromLobbyGroup, evr.LobbySessionFailure_NotALobbyGroupMod:
		t.Fatalf("code %d leaves the client's FIND MATCH bar stuck", f.ErrorCode)
	case evr.LobbySessionFailure_ServerIsLocked:
	default:
		t.Fatalf("code = %d, want ServerIsLocked", f.ErrorCode)
	}
}

func TestLockoutExpiryDue(t *testing.T) {
	now := time.Now()
	past, future := now.Add(-time.Minute).Unix(), now.Add(time.Minute).Unix()
	tests := []struct {
		name    string
		enabled bool
		state   EarlyQuitPlayerState
		want    bool
	}{
		{"moderator lockout over, system off", false, EarlyQuitPlayerState{PenaltyLevel: 3, PenaltyTimestamp: past, ModeratorPenaltyUntil: past}, true},
		{"moderator lockout over, system on", true, EarlyQuitPlayerState{PenaltyLevel: 3, PenaltyTimestamp: past, ModeratorPenaltyUntil: past}, true},
		{"moderator lockout running", false, EarlyQuitPlayerState{PenaltyLevel: 3, PenaltyTimestamp: future, ModeratorPenaltyUntil: future}, false},
		{"already sent", false, EarlyQuitPlayerState{PenaltyLevel: 3, PenaltyTimestamp: past, ModeratorPenaltyUntil: past, LastExpiryNotificationSent: now}, false},
		{"sent for an earlier lockout", false, EarlyQuitPlayerState{PenaltyLevel: 3, PenaltyTimestamp: past, ModeratorPenaltyUntil: past, LastExpiryNotificationSent: now.Add(-time.Hour)}, true},
		{"ladder penalty over, system off", false, EarlyQuitPlayerState{PenaltyLevel: 1, PenaltyTimestamp: past}, false},
		{"ladder penalty over, system on", true, EarlyQuitPlayerState{PenaltyLevel: 1, PenaltyTimestamp: past}, true},
		{"no penalty", true, EarlyQuitPlayerState{}, false},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			if got := lockoutExpiryDue(tt.enabled, &tt.state, now); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
