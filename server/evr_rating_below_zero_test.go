package server

import (
	"context"
	"math"
	"testing"

	"github.com/blugelabs/bluge"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/intinig/go-openskill/types"
	"go.uber.org/atomic"
)

// ratingBoardsNK has one player's two boards of a rating, marked as one that is counted match by match.
type ratingBoardsNK struct {
	*evrTestNakamaModule
	mu, sigma float64
}

func (n *ratingBoardsNK) LeaderboardRecordsList(_ context.Context, id string, _ []string, _ int, _ string, _ int64) ([]*api.LeaderboardRecord, []*api.LeaderboardRecord, string, string, error) {
	_, _, stat, _, err := ParseStatisticBoardID(id)
	if err != nil {
		return nil, nil, "", "", err
	}
	v := n.mu
	if stat == TeamSkillRatingSigmaStatisticID || stat == PlayerSkillRatingSigmaStatisticID {
		v = n.sigma
	}
	score, subscore, err := Float64ToScore(v)
	if err != nil {
		return nil, nil, "", "", err
	}
	return nil, []*api.LeaderboardRecord{{LeaderboardId: id, Score: score, Subscore: subscore,
		Metadata: `{"` + ratingBasisKey + `":"` + ratingBasisPerMatch + `"}`}}, "", "", nil
}

// A rating that fell to zero or below is the player's rating wherever it is read: from the boards, from a ticket's two
// numbers and from a match's player list.
func TestRatingBelowZero_ARatingOfZeroOrLessIsKept(t *testing.T) {
	const sigma = 2.5
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-6 }
	for _, mu := range []float64{-4.25, -0.1, 0, 0.1} {
		nk := &ratingBoardsNK{evrTestNakamaModule: newEvrTestNakamaModule(), mu: mu, sigma: sigma}
		for name, load := range map[string]func(context.Context, runtime.NakamaModule, string, string, evr.Symbol) (types.Rating, error){
			"team": MatchmakingRatingLoad, "player": MatchmakingPlayerRatingLoad,
		} {
			if r, err := load(context.Background(), nk, "a-player", "a-group", evr.ModeArenaPublic); err != nil || !near(r.Mu, mu) || !near(r.Sigma, sigma) {
				t.Errorf("a stored %s rating of %v (sigma %v) is read as %v (sigma %v), error %v", name, mu, sigma, r.Mu, r.Sigma, err)
			}
		}
		if r := NewRating(0, mu, sigma); !near(r.Mu, mu) || !near(r.Sigma, sigma) {
			t.Errorf("a ticket with the rating %v (sigma %v) is read as %v (sigma %v)", mu, sigma, r.Mu, r.Sigma)
		}
		if r := (&PlayerInfo{RatingMu: mu, RatingSigma: sigma}).Rating(); !near(r.Mu, mu) || !near(r.Sigma, sigma) {
			t.Errorf("a match's player with the rating %v (sigma %v) is rated from %v (sigma %v)", mu, sigma, r.Mu, r.Sigma)
		}
	}
}

// Control: who has no rating still starts with the default one, and a rating without a sigma gets one from its mu.
func TestRatingBelowZero_NoRatingIsStillTheDefault(t *testing.T) {
	def := NewDefaultRating()
	none, err := MatchmakingRatingLoad(context.Background(), newEvrTestNakamaModule(), "a-player", "a-group", evr.ModeArenaPublic)
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]types.Rating{
		"no boards": none, "no numbers": NewRating(0, 0.0, 0.0), "an unrated player": (&PlayerInfo{}).Rating(), "below zero, no sigma": NewRating(0, -3.0, 0.0),
	} {
		if r.Mu != def.Mu || math.Abs(r.Sigma-def.Sigma) > 1e-9 {
			t.Errorf("%s: %v (sigma %v), want the default %v (sigma %v)", name, r.Mu, r.Sigma, def.Mu, def.Sigma)
		}
	}
	if r := NewRating(0, 12.0, 0.0); r.Mu != 12 || r.Sigma != 4 {
		t.Errorf("12 with no sigma: %v (sigma %v), want 12 (sigma 4)", r.Mu, r.Sigma)
	}
}

// The search for a running match names the rating's bounds; below zero it is still a query the index can read.
func TestRatingBelowZero_ARatingBelowZeroCanSearch(t *testing.T) {
	p := &LobbySessionParameters{Mode: evr.ModeArenaPublic, MatchmakingRatingRange: 2, PartySize: atomic.NewInt64(1)}
	p.SetRating(NewRating(0, -0.1, 2.5))
	query := p.BackfillSearchQuery(true, false)
	parsed, err := ParseQueryString(query)
	if err != nil {
		t.Fatalf("%v: %s", err, query)
	}
	below, above := false, false
	for _, q := range parsed.(*bluge.BooleanQuery).MustNots() {
		if r, ok := q.(*bluge.NumericRangeQuery); ok {
			least, _ := r.Min()
			most, _ := r.Max()
			below = below || math.Abs(most+2.1) < 1e-6
			above = above || math.Abs(least-1.9) < 1e-6
		}
	}
	if !below || !above {
		t.Errorf("the search does not leave out what is under -2.1 (%t) and over 1.9 (%t): %s", below, above, query)
	}
}
