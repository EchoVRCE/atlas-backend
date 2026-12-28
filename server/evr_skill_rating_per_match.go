package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/intinig/go-openskill/types"
)

// The matchmaking rating (the TeamSkillRating boards) is a player's points per
// game in public arena and kills per match in public combat. Wins and losses do
// not enter into it.
//
// Mu is in proportion to that average: a player at the settings' average for the
// mode has the default mu (10), one with twice it has 20. Balancing two teams'
// mu therefore balances their combined points or kills per match. Sigma is how
// unsure the average still is. Recent matches count more: once settled, a match
// moves the average by about 1/20 of the difference.

const (
	DefaultArenaAveragePoints = 3.0
	DefaultCombatAverageKills = 6.0

	// perMatchNoise is how far one match lies from a player's average, in mu.
	// With the default sigma 10/3 the first match moves a new player's rating by
	// about a quarter of the difference; with the default tau 0.3 it settles at
	// 1/20 (tau / perMatchNoise).
	perMatchNoise = 6.0
	// perMatchMinMu is the rating of somebody who never scores. It is above 0
	// because without a sigma a mu of 0 reads as "no rating" (NewRating).
	perMatchMinMu = 0.5
	// perMatchMaxAverages caps one match, or a stored average, at this many
	// times the average.
	perMatchMaxAverages = 5.0

	// Marks a TeamSkillRating record as points or kills per match, or as set by
	// an operator. One without it is from when the rating was based on wins.
	ratingBasisKey      = "rating_basis"
	ratingBasisPerMatch = "per_match"
)

// perMatchMu is the mu of an average of value points (arena) or kills (combat).
func perMatchMu(mode evr.Symbol, value float64) float64 {
	defaults := GetRatingDefaults(&ServiceSettings().SkillRating)
	return max(perMatchMinMu, defaults.Mu*min(value/perMatchAssumedMean(mode), perMatchMaxAverages))
}

// perMatchValue is what the match counts for the player's rating: points in
// arena, kills in combat. ok is false when the match says nothing about them.
func perMatchValue(mode evr.Symbol, stats evr.MatchTypeStats) (value float64, ok bool) {
	switch mode {
	case evr.ModeArenaPublic:
		value, ok = float64(stats.Points), true
	case evr.ModeCombatPublic:
		// The game leaves out stats that are 0, so no kills is only known to be
		// none when the player was hurt or hurt somebody.
		value = stats.CombatKills
		ok = value > 0 || stats.CombatDeaths > 0 || stats.CombatDamage > 0 || stats.CombatDamageTaken > 0
	}
	return value, ok && value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

// ratePerMatch is the rating after a match with value points or kills.
func ratePerMatch(r types.Rating, mode evr.Symbol, value float64) types.Rating {
	tau := GetRatingDefaults(&ServiceSettings().SkillRating).Tau
	if tau <= 0 {
		tau = 0.3
	}
	variance := r.Sigma*r.Sigma + tau*tau
	gain := variance / (variance + perMatchNoise*perMatchNoise)
	r.Mu += gain * (perMatchMu(mode, value) - r.Mu)
	r.Sigma = math.Sqrt(variance * (1 - gain))
	return r
}

// ratingFromTotals is the rating of a player who has total points or kills in
// games matches. With few games it stays near the default.
func ratingFromTotals(mode evr.Symbol, total, games float64) types.Rating {
	r := NewDefaultRating()
	if games < 1 || total < 0 {
		return r
	}
	prior, seen := 1/(r.Sigma*r.Sigma), games/(perMatchNoise*perMatchNoise)
	r.Mu = (r.Mu*prior + perMatchMu(mode, total/games)*seen) / (prior + seen)
	// No surer than somebody rated match by match ever gets, so that the rating
	// still follows how they play now.
	tau := GetRatingDefaults(&ServiceSettings().SkillRating).Tau
	r.Sigma = max(1/math.Sqrt(prior+seen), math.Sqrt(tau*perMatchNoise))
	return r
}

// MatchmakingRatingLoad is the player's matchmaking rating in a guild and mode:
// the stored one, or, for a player not rated since it became points or kills per
// match, one worked out from their all-time totals.
func MatchmakingRatingLoad(ctx context.Context, nk runtime.NakamaModule, userID, groupID string, mode evr.Symbol) (types.Rating, error) {
	record, mu, err := ratingBoardRead(ctx, nk, userID, groupID, mode, TeamSkillRatingMuStatisticID)
	if err != nil {
		return NewDefaultRating(), err
	}
	if record != nil {
		metadata := map[string]any{}
		// Unreadable metadata is a record without the mark.
		_ = json.Unmarshal([]byte(record.GetMetadata()), &metadata)
		if metadata[ratingBasisKey] == ratingBasisPerMatch {
			_, sigma, err := ratingBoardRead(ctx, nk, userID, groupID, mode, TeamSkillRatingSigmaStatisticID)
			if err != nil {
				return NewDefaultRating(), err
			}
			return NewRating(0, mu, sigma), nil
		}
	}

	var totalStat string
	var gameStats []string
	switch mode {
	case evr.ModeArenaPublic:
		totalStat, gameStats = "Points", []string{"ArenaWins", "ArenaLosses"}
	case evr.ModeCombatPublic:
		totalStat, gameStats = "CombatKills", []string{"CombatWins", "CombatLosses", "CombatTies"}
	default:
		return NewDefaultRating(), nil
	}
	games := 0.0
	for _, stat := range gameStats {
		_, n, err := ratingBoardRead(ctx, nk, userID, groupID, mode, stat)
		if err != nil {
			return NewDefaultRating(), err
		}
		games += n
	}
	if games == 0 {
		return NewDefaultRating(), nil
	}
	_, total, err := ratingBoardRead(ctx, nk, userID, groupID, mode, totalStat)
	if err != nil {
		return NewDefaultRating(), err
	}
	return ratingFromTotals(mode, total, games), nil
}

// ratingBoardRead is the player's record on an all-time board and its value; nil
// and 0 when there is none.
func ratingBoardRead(ctx context.Context, nk runtime.NakamaModule, userID, groupID string, mode evr.Symbol, statName string) (*api.LeaderboardRecord, float64, error) {
	boardID := StatisticBoardID(groupID, mode, statName, evr.ResetScheduleAllTime)
	_, records, _, _, err := nk.LeaderboardRecordsList(ctx, boardID, []string{userID}, 1, "", 0)
	if err != nil {
		if errors.Is(err, ErrLeaderboardNotFound) || errors.Is(err, runtime.ErrLeaderboardNotFound) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	if len(records) == 0 {
		return nil, 0, nil
	}
	value, err := ScoreToFloat64(records[0].Score, records[0].Subscore)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to decode score for %s: %w", statName, err)
	}
	return records[0], value, nil
}

// ratePlayersPerMatch is each player's new rating after a match, by session id.
// Players who joined late are not in it: part of a match says little about their
// points or kills in a whole one.
func ratePlayersPerMatch(logger runtime.Logger, label *MatchLabel, players []PlayerInfo, statsByPlayer map[evr.EvrId]evr.MatchTypeStats) map[string]types.Rating {
	ratings := make(map[string]types.Rating, len(players))
	total := 0.0
	for _, p := range players {
		stats, ok := statsByPlayer[p.EvrID]
		if !ok || !p.IsCompetitor() || p.IsBackfill() {
			continue
		}
		value, ok := perMatchValue(label.Mode, stats)
		if !ok {
			continue
		}
		ratings[p.SessionID] = ratePerMatch(p.Rating(), label.Mode, value)
		total += value
	}
	if len(ratings) > 0 {
		// The mean over many matches is what arena_average_points and
		// combat_average_kills should be set to.
		logger.WithFields(map[string]any{
			"mode":            label.Mode.String(),
			"players":         len(ratings),
			"mean_per_player": total / float64(len(ratings)),
			"assumed_mean":    perMatchAssumedMean(label.Mode),
		}).Info("Rated players by points or kills")
	}
	return ratings
}

func perMatchAssumedMean(mode evr.Symbol) float64 {
	config := ServiceSettings().SkillRating
	if mode == evr.ModeCombatPublic {
		if config.CombatAverageKills > 0 {
			return config.CombatAverageKills
		}
		return DefaultCombatAverageKills
	}
	if config.ArenaAveragePoints > 0 {
		return config.ArenaAveragePoints
	}
	return DefaultArenaAveragePoints
}
