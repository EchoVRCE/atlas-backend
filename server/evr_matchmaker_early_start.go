package server

import (
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

const (
	combatFullMatchSize = matchmakerTeamSize * 2 // what the matchmaker forms, not what a match holds

	DefaultCombatEarlyStartMinPlayers  = 4
	DefaultCombatEarlyStartMaxWaitSecs = 45
	DefaultCombatEarlyStartHorizonSecs = 60
	// Fewest hours of watching before a match is started early: 3 days.
	DefaultCombatEarlyStartLearnHours = 72
)

// combatEarlyStarts picks which undersized combat candidates may start now, by
// the session id of each one's first player. Without it an undersized match waits
// for the failsafe timeout. nil when the switch is off.
//
// A candidate starts when not enough of the guild's online players are expected
// to queue for combat soon to fill it, or when its longest wait has reached the
// cap. With no recent forecast only the cap can start it. Until the predictor has
// watched for long enough nothing starts: what would have is only logged.
func (m *SkillBasedMatchmaker) combatEarlyStarts(logger runtime.Logger, settings *GlobalMatchmakingSettings, entries []runtime.MatchmakerEntry, candidates [][]runtime.MatchmakerEntry, now time.Time) map[string]struct{} {
	if settings == nil || !settings.EnableCombatEarlyStart || m.queuePredictor == nil || len(entries) == 0 {
		return nil
	}
	if mode, _ := entries[0].GetProperties()["game_mode"].(string); mode != evr.ModeCombatPublic.String() {
		return nil
	}

	minPlayers := settings.CombatEarlyStartMinPlayers
	if minPlayers < DefaultCombatEarlyStartMinPlayers {
		minPlayers = DefaultCombatEarlyStartMinPlayers // never under 2v2
	}
	maxWait := time.Duration(settings.CombatEarlyStartMaxWaitSecs) * time.Second
	if maxWait <= 0 {
		maxWait = DefaultCombatEarlyStartMaxWaitSecs * time.Second
	}
	horizon := time.Duration(settings.CombatEarlyStartHorizonSecs) * time.Second
	if horizon <= 0 {
		horizon = DefaultCombatEarlyStartHorizonSecs * time.Second
	}

	learnHours := max(settings.CombatEarlyStartLearnHours, DefaultCombatEarlyStartLearnHours)
	learning := !m.queuePredictor.Learned(time.Duration(learnHours) * time.Hour)

	// The players of each guild still short of a full match: those left over from
	// the full candidates, whether or not they made it into a small one.
	queuedUsers := make(map[string]struct{}, len(entries))
	waiting := make(map[string]int)
	for _, e := range entries {
		queuedUsers[e.GetPresence().GetUserId()] = struct{}{}
		groupID, _ := e.GetProperties()["group_id"].(string)
		waiting[groupID]++
	}
	for _, c := range candidates {
		if len(c) < combatFullMatchSize {
			continue
		}
		for _, e := range c {
			groupID, _ := e.GetProperties()["group_id"].(string)
			waiting[groupID]--
		}
	}

	starts := make(map[string]struct{})
	for _, c := range candidates {
		if len(c) < minPlayers || len(c) >= combatFullMatchSize {
			continue
		}
		// Guilds never play together: a mixed candidate is never started.
		groupID, ok := candidateGroupID(c)
		if !ok {
			continue
		}

		var longestWait time.Duration
		for _, e := range c {
			if ts, ok := e.GetProperties()["timestamp"].(float64); ok && ts > 0 {
				longestWait = max(longestWait, now.Sub(time.Unix(int64(ts), 0)))
			}
		}
		expected, known := m.queuePredictor.ExpectedCombatJoiners(groupID, queuedUsers, horizon, now)
		needed := combatFullMatchSize - waiting[groupID]

		reason := ""
		switch {
		case longestWait >= maxWait:
			reason = "max_wait"
		case known && expected < float64(needed):
			reason = "too_few_expected"
		}
		if reason != "" && !learning {
			starts[c[0].GetPresence().GetSessionId()] = struct{}{}
		}
		logger.WithFields(map[string]any{
			"group_id":          groupID,
			"start":             reason != "" && !learning,
			"would_start":       reason != "",
			"learning":          learning,
			"reason":            reason,
			"players":           len(c),
			"needed":            needed,
			"expected_joiners":  expected,
			"forecast_known":    known,
			"longest_wait_secs": longestWait.Seconds(),
		}).Info("Combat early start decision")
	}
	return starts
}

// candidateGroupID is the one guild all of the candidate's players queued in.
func candidateGroupID(candidate []runtime.MatchmakerEntry) (string, bool) {
	groupID := ""
	for _, e := range candidate {
		g, _ := e.GetProperties()["group_id"].(string)
		if g == "" || (groupID != "" && g != groupID) {
			return "", false
		}
		groupID = g
	}
	return groupID, groupID != ""
}
