package server

import (
	"context"
	"errors"
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// statBoardNK serves one player's all-time boards. basis is the metadata of the
// rating records.
type statBoardNK struct {
	*evrTestNakamaModule
	groupID string
	mode    evr.Symbol
	values  map[string]float64
	basis   string
	fail    string // stat whose read fails
}

func (n *statBoardNK) LeaderboardRecordsList(_ context.Context, id string, owners []string, _ int, _ string, _ int64) ([]*api.LeaderboardRecord, []*api.LeaderboardRecord, string, string, error) {
	if n.fail != "" && id == StatisticBoardID(n.groupID, n.mode, n.fail, evr.ResetScheduleAllTime) {
		return nil, nil, "", "", errors.New("read failed")
	}
	for stat, v := range n.values {
		if id == StatisticBoardID(n.groupID, n.mode, stat, evr.ResetScheduleAllTime) {
			score, sub, err := Float64ToScore(v)
			if err != nil {
				return nil, nil, "", "", err
			}
			return nil, []*api.LeaderboardRecord{{LeaderboardId: id, OwnerId: owners[0], Score: score, Subscore: sub, Metadata: n.basis}}, "", "", nil
		}
	}
	return nil, nil, "", "", nil
}

func perMatchTestSettings(t *testing.T) {
	t.Helper()
	settings := &ServiceSettingsData{}
	FixDefaultServiceSettings(nil, settings)
	withServiceSettings(t, settings)
}

func TestMatchmakingRatingLoad_PerMatch(t *testing.T) {
	perMatchTestSettings(t)
	const group, user = "00000000-0000-4000-8000-0000000c0de1", "u1"
	perMatch := `{"rating_basis":"per_match"}`
	def := NewDefaultRating()
	load := func(mode evr.Symbol, basis, fail string, values map[string]float64) (float64, float64, error) {
		r, err := MatchmakingRatingLoad(context.Background(), &statBoardNK{evrTestNakamaModule: newEvrTestNakamaModule(), groupID: group, mode: mode, values: values, basis: basis, fail: fail}, user, group, mode)
		return r.Mu, r.Sigma, err
	}

	t.Run("a stored per-match rating is used", func(t *testing.T) {
		mu, sigma, err := load(evr.ModeArenaPublic, perMatch, "", map[string]float64{"TeamSkillRatingMu": 21, "TeamSkillRatingSigma": 1.5, "Points": 0, "ArenaWins": 500})
		require.NoError(t, err)
		require.InDelta(t, 21, mu, 1e-6)
		require.InDelta(t, 1.5, sigma, 1e-6)
	})
	t.Run("an old win-based rating is not", func(t *testing.T) {
		// 6 points a game over 400 games, twice the average.
		mu, sigma, err := load(evr.ModeArenaPublic, `{"discord_id":"1"}`, "", map[string]float64{"TeamSkillRatingMu": 45, "TeamSkillRatingSigma": 1.5, "Points": 2400, "ArenaWins": 20, "ArenaLosses": 380})
		require.NoError(t, err)
		require.InDelta(t, 20, mu, 0.5)
		require.Less(t, sigma, def.Sigma)
	})
	t.Run("combat goes by kills", func(t *testing.T) {
		low, _, err := load(evr.ModeCombatPublic, "", "", map[string]float64{"CombatKills": 300, "CombatWins": 90, "CombatLosses": 8, "CombatTies": 2})
		require.NoError(t, err)
		high, _, err := load(evr.ModeCombatPublic, "", "", map[string]float64{"CombatKills": 1200, "CombatWins": 8, "CombatLosses": 90, "CombatTies": 2})
		require.NoError(t, err)
		require.InDelta(t, 5.2, low, 0.5) // 3 a match, half the average
		require.InDelta(t, 19.7, high, 0.5)
	})
	t.Run("one good game says little", func(t *testing.T) {
		mu, _, err := load(evr.ModeArenaPublic, "", "", map[string]float64{"Points": 15, "ArenaWins": 1})
		require.NoError(t, err)
		require.Greater(t, mu, def.Mu)
		require.Less(t, mu, 2*def.Mu)
	})
	t.Run("nothing known is the default", func(t *testing.T) {
		mu, sigma, err := load(evr.ModeCombatPublic, "", "", nil)
		require.NoError(t, err)
		require.Equal(t, def.Mu, mu)
		require.Equal(t, def.Sigma, sigma)
	})
	t.Run("a failed read is reported with the default", func(t *testing.T) {
		for _, stat := range []string{"TeamSkillRatingMu", "Points"} {
			mu, _, err := load(evr.ModeArenaPublic, "", stat, map[string]float64{"Points": 90, "ArenaWins": 10})
			require.Error(t, err, stat)
			require.Equal(t, def.Mu, mu)
		}
	})
}

func TestRatePerMatch_SettlesOnTheAverage(t *testing.T) {
	perMatchTestSettings(t)
	r := NewDefaultRating()
	first := ratePerMatch(r, evr.ModeCombatPublic, 12)
	require.InDelta(t, 12.4, first.Mu, 0.1, "one match moves a new player about a quarter of the way")
	for range 300 {
		r = ratePerMatch(r, evr.ModeCombatPublic, 12)
	}
	require.InDelta(t, 20, r.Mu, 0.1)
	require.Less(t, r.Sigma, NewDefaultRating().Sigma)

	for range 300 {
		r = ratePerMatch(r, evr.ModeCombatPublic, 0)
	}
	require.InDelta(t, perMatchMinMu, r.Mu, 0.1, "it follows how they play now")
	require.Positive(t, r.Mu)
	require.Equal(t, perMatchMu(evr.ModeArenaPublic, 1000), perMatchMu(evr.ModeArenaPublic, 15), "one freak match is capped")
}

func TestRatePlayersPerMatch_WhoIsRated(t *testing.T) {
	perMatchTestSettings(t)
	id := func(n uint64) evr.EvrId { return evr.EvrId{PlatformCode: 4, AccountId: n} }
	players := []PlayerInfo{
		{SessionID: "scorer", EvrID: id(1), Team: BlueTeam},
		{SessionID: "passenger", EvrID: id(2), Team: BlueTeam},
		{SessionID: "late", EvrID: id(3), Team: OrangeTeam, JoinTime: 120000},
		{SessionID: "spectator", EvrID: id(4), Team: Spectator},
		{SessionID: "unreported", EvrID: id(5), Team: OrangeTeam},
	}
	// Both blue players won; only the points differ.
	stats := map[evr.EvrId]evr.MatchTypeStats{
		id(1): {ArenaWins: 1, Points: 9},
		id(2): {ArenaWins: 1},
		id(3): {ArenaLosses: 1, Points: 9},
		id(4): {Points: 9},
	}
	logger := NewRuntimeGoLogger(zap.NewNop())
	got := ratePlayersPerMatch(logger, &MatchLabel{Mode: evr.ModeArenaPublic}, players, stats)
	require.Len(t, got, 2)
	require.Greater(t, got["scorer"].Mu, NewDefaultRating().Mu)
	require.Less(t, got["passenger"].Mu, NewDefaultRating().Mu)

	// No kills is a rating of its own, but a payload with no combat stats is not.
	combat := map[evr.EvrId]evr.MatchTypeStats{id(1): {CombatDeaths: 5}, id(2): {CombatWins: 1}}
	got = ratePlayersPerMatch(logger, &MatchLabel{Mode: evr.ModeCombatPublic}, players, combat)
	require.Len(t, got, 1)
	require.Less(t, got["scorer"].Mu, NewDefaultRating().Mu)
}
