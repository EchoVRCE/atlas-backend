package server

import (
	"testing"
	"time"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

// Completed matches raise the loyalty tier; before, only the moderator reset re-derived it, so it stayed 0.
func TestLoyaltyTierRisesWithCompletedMatches(t *testing.T) {
	cfg := evr.NewDefaultSNSEarlyQuitConfig()
	s := NewEarlyQuitPlayerState()
	for i := 0; i < 9; i++ {
		s.IncrementCompletedMatches()
		s.resolveSteadyLevel(cfg)
	}
	if s.SteadyPlayerLevel != 0 {
		t.Fatalf("9 matches: tier %d, want 0", s.SteadyPlayerLevel)
	}
	s.IncrementCompletedMatches()
	s.resolveSteadyLevel(cfg)
	if s.SteadyPlayerLevel != 1 {
		t.Fatalf("10 matches: tier %d, want 1", s.SteadyPlayerLevel)
	}
}

// An early quit lowers the stay ratio, and the penalty path re-derives the tier with it.
func TestEarlyQuitLowersLoyaltyTier(t *testing.T) {
	cfg := evr.NewDefaultSNSEarlyQuitConfig()
	s := NewEarlyQuitPlayerState()
	for i := 0; i < 10; i++ {
		s.IncrementCompletedMatches()
	}
	s.resolveSteadyLevel(cfg)
	if s.SteadyPlayerLevel != 1 {
		t.Fatalf("setup: tier %d, want 1", s.SteadyPlayerLevel)
	}
	s.IncrementEarlyQuit()
	s.IncrementEarlyQuit()
	s.applyLadderPenalty(cfg, 1_800_000_000)
	if s.SteadyPlayerLevel != 0 {
		t.Fatalf("2 quits in 10: tier %d, want 0 (ratio 0.8 < 0.9)", s.SteadyPlayerLevel)
	}
}

func TestModeratorLockoutLeft(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := NewEarlyQuitPlayerState()
	if left := s.moderatorLockoutLeft(now); left != 0 {
		t.Fatalf("no lockout: got %v", left)
	}
	s.ModeratorPenaltyUntil = now.Unix() + 90
	if left := s.moderatorLockoutLeft(now); left != 90*time.Second {
		t.Fatalf("running lockout: got %v", left)
	}
	s.ModeratorPenaltyUntil = now.Unix()
	if left := s.moderatorLockoutLeft(now); left != 0 {
		t.Fatalf("ended lockout: got %v", left)
	}
}

func TestLoginSendsARunningLockoutWithThePenaltySystemOff(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	locked := NewEarlyQuitPlayerState()
	locked.ModeratorPenaltyUntil = now.Unix() + 60
	free := NewEarlyQuitPlayerState()
	if !loginSendsEarlyQuit(false, false, locked, now) {
		t.Fatal("a running lockout must be sent at login")
	}
	if loginSendsEarlyQuit(false, false, free, now) {
		t.Fatal("nothing to send with the system off and no lockout")
	}
	if !loginSendsEarlyQuit(true, false, free, now) {
		t.Fatal("the penalty system sends at every login")
	}
	if loginSendsEarlyQuit(true, true, locked, now) {
		t.Fatal("silent mode sends nothing")
	}
}
