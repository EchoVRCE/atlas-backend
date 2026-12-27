package server

// Combat winner (#775): a combat post-match payload carries CombatWins /
// CombatLosses, not ArenaWins / ArenaLosses. blueWins in processPostMatchMessages
// is the result kept in the match history. The matchmaking rating goes by points
// or kills and must not follow it.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// combatWinnerPayload is a combat winner's POST_MATCH_MATCH_TYPE_STATS as the
// game sent it, identity anonymised (the recorded sample in #771). Note: no
// ArenaWins, no ArenaLosses; the win is "CombatWins":1.
const combatWinnerPayload = `{"message":"process post-match match type stats","message_type":"POST_MATCH_MATCH_TYPE_STATS","userid":"OVR-ORG-0000000000000000","[session][uuid]":"{00000000-0000-0000-0000-000000000000}","match_type":"Echo_Combat","stats":{"XP":1450,"CombatWins":1,"CombatWinPercentage":100.000000,"CombatPointCaptureGamesPlayed":1,"CombatPointCaptureWins":1,"CombatPointCaptureWinPercentage":100.000000,"CombatMVPs":1,"CombatKills":7,"CombatDeaths":4,"CombatDamage":1607.402100,"CombatDamageTaken":1248.424683,"CombatEliminations":7,"CombatObjectiveEliminations":3,"CombatObjectiveTime":253.187057,"CombatObjectiveDamage":1030.936035,"CombatAverageEliminationDeathRatio":1.750000,"CombatBestEliminationStreak":4,"CombatHealing":287.646820,"CombatStuns":2,"CombatSoloKills":7,"CombatHeadshotKills":4,"CombatHillCaptures":5,"CombatHillDefends":1}}`

type combatWinnerNK struct {
	*evrTestNakamaModule
	label *MatchLabel
}

func (n *combatWinnerNK) MatchGet(_ context.Context, id string) (*api.Match, error) {
	if id != n.label.ID.String() {
		return nil, nil
	}
	data, err := json.Marshal(n.label)
	if err != nil {
		return nil, err
	}
	return &api.Match{MatchId: id, Label: wrapperspb.String(string(data))}, nil
}

// No stored ratings: MatchmakingRatingLoad returns the default rating.
func (n *combatWinnerNK) LeaderboardRecordsList(context.Context, string, []string, int, string, int64) ([]*api.LeaderboardRecord, []*api.LeaderboardRecord, string, string, error) {
	return nil, nil, "", "", nil
}

type postMatchRatings struct {
	blueMu, orangeMu float64 // PlayerSkillRatingMu
	n                int     // PlayerSkillRatingMu entries written

	blueTeamMu, orangeTeamMu float64 // TeamSkillRatingMu, the matchmaking rating
	nTeam                    int
}

// runCombatPostMatch feeds a two-player match (blue, orange) through
// processPostMatchMessages. blueKey / orangeKey replace the sample's
// "CombatWins":1 in each player's payload. sbmm is enable_skill_based_mm.
func runCombatPostMatch(t *testing.T, mode evr.Symbol, blueKey, orangeKey string, sbmm bool, logger runtime.Logger) postMatchRatings {
	t.Helper()
	const blueXPID, orangeXPID = "OVR-ORG-1000000000000011", "OVR-ORG-1000000000000012"
	blueRaw := strings.ReplaceAll(strings.ReplaceAll(combatWinnerPayload, "OVR-ORG-0000000000000000", blueXPID), `"CombatWins":1`, blueKey)
	// No loser sample is recorded anywhere; orange's payload is the winner's with the win renamed to its result key.
	orangeRaw := strings.ReplaceAll(strings.ReplaceAll(combatWinnerPayload, "OVR-ORG-0000000000000000", orangeXPID), `"CombatWins":1`, orangeKey)
	blueMsg, err := evr.UnmarshalRemoteLog([]byte(blueRaw))
	if err != nil {
		t.Fatal(err)
	}
	orangeMsg, err := evr.UnmarshalRemoteLog([]byte(orangeRaw))
	if err != nil {
		t.Fatal(err)
	}

	blueX, _ := evr.ParseEvrId(blueXPID)
	orangeX, _ := evr.ParseEvrId(orangeXPID)
	matchID := MatchID{UUID: uuid.Must(uuid.FromString("00000000-0000-4000-8000-00000000c110")), Node: "winnernode"}
	groupID := uuid.Must(uuid.FromString("00000000-0000-4000-8000-00000000c111"))
	label := &MatchLabel{
		ID: matchID, Mode: mode, GroupID: &groupID,
		Players: []PlayerInfo{
			{UserID: "00000000-0000-4000-8000-00000000c121", SessionID: "00000000-0000-4000-8000-00000000c131", EvrID: *blueX, Team: BlueTeam, DisplayName: "synthetic-blue"},
			{UserID: "00000000-0000-4000-8000-00000000c122", SessionID: "00000000-0000-4000-8000-00000000c132", EvrID: *orangeX, Team: OrangeTeam, DisplayName: "synthetic-orange"},
		},
	}
	nk := &combatWinnerNK{evrTestNakamaModule: newEvrTestNakamaModule(), label: label}

	settings := &ServiceSettingsData{}
	FixDefaultServiceSettings(nil, settings)
	settings.Matchmaking.EnableSBMM = sbmm
	withServiceSettings(t, settings)

	queue := &StatisticsQueue{logger: logger, ch: make(chan []*StatisticsQueueEntry, 64)}
	// A game-server operator (invalid XPID) may submit on behalf of players.
	s := &EventRemoteLogSet{Node: "winnernode", UserID: "00000000-0000-4000-8000-00000000c1ff", SessionID: "00000000-0000-4000-8000-00000000c1fe", XPID: evr.EvrId{}}
	if err := s.processPostMatchMessages(context.Background(), logger, nil, nk, NewLocalSessionRegistry(&testMetrics{}), queue, matchID, []evr.RemoteLog{blueMsg, orangeMsg}); err != nil {
		t.Fatalf("processPostMatchMessages: %v", err)
	}

	mu, teamMu := map[string]float64{}, map[string]float64{}
	for len(queue.ch) > 0 {
		for _, e := range <-queue.ch {
			into := mu
			switch e.BoardMeta.StatName {
			case PlayerSkillRatingMuStatisticID:
			case TeamSkillRatingMuStatisticID:
				into = teamMu
				if e.Metadata[ratingBasisKey] != ratingBasisPerMatch {
					t.Errorf("the matchmaking rating is not marked as per match: %v", e.Metadata)
				}
			default:
				continue
			}
			v, err := ScoreToFloat64(e.Score, e.Subscore)
			if err != nil {
				t.Fatal(err)
			}
			into[e.UserID] = v
		}
	}
	blue, orange := label.Players[0].UserID, label.Players[1].UserID
	return postMatchRatings{
		blueMu: mu[blue], orangeMu: mu[orange], n: len(mu),
		blueTeamMu: teamMu[blue], orangeTeamMu: teamMu[orange], nTeam: len(teamMu),
	}
}

// The winner fix. Blue won a public combat match; blue's payload says CombatWins,
// orange's says CombatLosses, and either one alone must give blue the match. The
// arena keys are still read. Red before: CombatWins was not a field of
// evr.MatchTypeStats and blueWins stayed false.
func TestCombatBlueWins_FromPayload(t *testing.T) {
	for _, tc := range []struct {
		name          string
		team          TeamIndex
		key           string
		decided, blue bool
	}{
		{"blue won", BlueTeam, `"CombatWins":1`, true, true},
		{"orange lost", OrangeTeam, `"CombatLosses":1`, true, true},
		{"orange won", OrangeTeam, `"CombatWins":1`, true, false},
		{"blue lost", BlueTeam, `"CombatLosses":1`, true, false},
		{"blue won, arena key", BlueTeam, `"ArenaWins":1`, true, true},
		{"orange lost, arena key", OrangeTeam, `"ArenaLosses":1`, true, true},
		{"tie", BlueTeam, `"CombatTies":1`, false, false},
		{"no result", BlueTeam, `"CombatMVPs":1`, false, false},
	} {
		msg, err := evr.UnmarshalRemoteLog([]byte(strings.ReplaceAll(combatWinnerPayload, `"CombatWins":1`, tc.key)))
		if err != nil {
			t.Fatal(err)
		}
		decided, blue := combatBlueWins(tc.team, msg.(*evr.RemoteLogPostMatchTypeStats).Stats)
		if decided != tc.decided || blue != tc.blue {
			t.Errorf("%s: decided=%v blue=%v, want %v %v", tc.name, decided, blue, tc.decided, tc.blue)
		}
	}
}

// With SBMM off arena writes no ratings (and neither does combat: both follow
// enable_skill_based_mm, which stays on in production).
func TestArenaPostMatch_SBMMOff_NoRatingWrites(t *testing.T) {
	r := runCombatPostMatch(t, evr.ModeArenaPublic, `"ArenaWins":1`, `"ArenaLosses":1`, false, NewRuntimeGoLogger(zap.NewNop()))
	if r.n != 0 || r.nTeam != 0 {
		t.Errorf("arena with SBMM off wrote %d rating entries", r.n+r.nTeam)
	}
}

// A combat match with no decided winner moves no individual rating. A tie reports
// neither CombatWins nor CombatLosses (here the key is renamed to CombatTies,
// which evr.MatchTypeStats does not parse on main); the same goes for a payload
// with no result key at all. It is logged at Info with the reason.
// Red before: such a match was rated as an orange win. The kills still count
// for the matchmaking rating.
func TestCombatPostMatch_NoDecidedWinner_MovesNoRating(t *testing.T) {
	const sbmm = true
	{
		for _, key := range []string{`"CombatTies":1`, `"CombatMVPs":1`} {
			core, logs := observer.New(zapcore.InfoLevel)
			r := runCombatPostMatch(t, evr.ModeCombatPublic, key, key, sbmm, NewRuntimeGoLogger(zap.New(core)))
			if r.n != 0 {
				t.Errorf("sbmm=%v %s: an undecided match wrote %d rating entries (blue mu=%.4f orange mu=%.4f)", sbmm, key, r.n, r.blueMu, r.orangeMu)
			}
			if r.nTeam != 2 {
				t.Errorf("%s: the kills of an undecided match rated %d players, want 2", key, r.nTeam)
			}
			recs := logs.FilterMessage("Combat match has no decided winner; individual player ratings not updated").All()
			if len(recs) != 1 || recs[0].Level != zapcore.InfoLevel {
				t.Errorf("sbmm=%v %s: expected one Info record, got %d", sbmm, key, len(recs))
			}
		}
	}
}

// The matchmaking rating goes by kills (combat) and points (arena): both players
// got the same, so winning makes no difference, and in arena more points beat a win.
func TestPostMatch_MatchmakingRatingIgnoresTheResult(t *testing.T) {
	logger := NewRuntimeGoLogger(zap.NewNop())
	same := runCombatPostMatch(t, evr.ModeCombatPublic, `"CombatWins":1`, `"CombatLosses":1`, true, logger)
	if same.nTeam != 2 || same.blueTeamMu != same.orangeTeamMu {
		t.Errorf("same kills, but the winner is rated %.4f and the loser %.4f", same.blueTeamMu, same.orangeTeamMu)
	}
	arena := runCombatPostMatch(t, evr.ModeArenaPublic, `"ArenaWins":1,"Points":2`, `"ArenaLosses":1,"Points":10`, true, logger)
	if arena.orangeTeamMu <= arena.blueTeamMu {
		t.Errorf("the loser had 10 points to the winner's 2, but is rated %.4f to %.4f", arena.orangeTeamMu, arena.blueTeamMu)
	}
}
