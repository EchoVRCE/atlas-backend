package server

import (
	"context"
	"slices"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// blockQueue puts arena players into a real matchmaker with the tickets their searches would submit (MatchmakingParameters)
// and runs one round. blocks: player i has blocked the players blocks[i]. sizes: the players of each ticket; its first one leads it.
func blockQueue(t *testing.T, sizes []int, blocks map[int][]int) (users []string, matches [][]*MatchmakerEntry) {
	t.Helper()
	original := ServiceSettings()
	ServiceSettingsUpdate(&ServiceSettingsData{Matchmaking: GlobalMatchmakingSettings{EnableSBMM: true}})
	defer ServiceSettingsUpdate(original)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, zap.NewNop())
	defer cleanup()
	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(zap.NewNop()))

	total := 0
	for _, n := range sizes {
		total += n
	}
	for range total {
		users = append(users, uuid.Must(uuid.NewV4()).String())
	}
	guild, config := uuid.Must(uuid.NewV4()), DefaultMatchmakerTicketConfigs[evr.ModeArenaPublic]
	first := 0
	for _, n := range sizes {
		params := makeMatchmakeTestLobbyParams(uuid.FromStringOrNil(users[first]), guild, evr.ModeArenaPublic, int64(n))
		params.EnableSBMM, params.MaxServerRTT = true, 180
		for _, i := range blocks[first] {
			params.BlockedIDs = append(params.BlockedIDs, users[i])
		}
		query, strs, nums := params.MatchmakingParameters(&config)
		nums[RTTPropertyPrefix+"test"] = 40
		presences := make([]*MatchmakerPresence, 0, n)
		for _, user := range users[first : first+n] {
			presences = append(presences, &MatchmakerPresence{UserId: user, SessionId: "session-" + user, Username: "player", Node: "testnode"})
		}
		session, party := presences[0].SessionId, ""
		if n > 1 {
			session, party = "", "party-"+users[first]
		}
		_, _, err := matchmaker.Add(context.Background(), presences, session, party, query, config.MinCount, config.MaxCount, config.CountMultiple, strs, nums)
		require.NoError(t, err)
		first += n
	}
	matches, _ = runProcessorCycle(matchmaker)
	return users, matches
}

// Two players of whom one has blocked the other are never put into one arena match. The one who is kept out of a match is
// first in line for the next one, so most rounds still match everybody; only when both are among the last eight of the queue
// do these come out short, until the next round.
func TestBlockList_BlockedPlayersAreNotInOneMatch(t *testing.T) {
	solos := func(n int) []int { return slices.Repeat([]int{1}, n) }
	for _, tc := range []struct {
		name   string
		sizes  []int
		blocks map[int][]int
		least  int // full matches in every round
		best   int // and in the best of them
	}{
		{"one blocks the other", solos(16), map[int][]int{0: {1}}, 1, 2},
		{"both block each other", solos(16), map[int][]int{3: {9}, 9: {3}}, 1, 2},
		{"nine search", solos(9), map[int][]int{0: {1}}, 1, 1},
		{"one has blocked three", solos(24), map[int][]int{5: {6, 7, 8}}, 2, 3},
		{"one has blocked a member of a party", []int{4, 4, 4, 1, 1, 1, 1}, map[int][]int{12: {2}}, 1, 2},
		{"nobody has blocked anybody", solos(16), nil, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			best := 0
			for range 12 { // the queue's order is another one each time
				users, matches := blockQueue(t, tc.sizes, tc.blocks)
				full := 0
				for _, match := range matches {
					if len(match) == 8 {
						full++
					}
					in := make(map[string]bool, len(match))
					for _, e := range match {
						in[e.Presence.UserId] = true
					}
					for who, blocked := range tc.blocks {
						for _, i := range blocked {
							require.False(t, in[users[who]] && in[users[i]], "player %d has blocked player %d and is in a match with them", who, i)
						}
					}
				}
				require.GreaterOrEqual(t, full, tc.least, "full matches in this round")
				best = max(best, full)
			}
			require.Equal(t, tc.best, best, "full matches in the best round")
		})
	}
}

// The search for a running arena match leaves out those with a player the searching one has blocked, as it does in the other
// modes.
func TestBlockList_ArenaBackfillAsksForNoBlockedPlayer(t *testing.T) {
	blocked := uuid.Must(uuid.NewV4()).String()
	for _, mode := range []evr.Symbol{evr.ModeArenaPublic, evr.ModeCombatPublic, evr.ModeSocialPublic} {
		params := makeMatchmakeTestLobbyParams(uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4()), mode, 1)
		clause := "-label.players.user_id:" + Query.CreateMatchPattern([]string{blocked})
		require.NotContains(t, params.BackfillSearchQuery(false, false), "players.user_id")
		params.BlockedIDs = []string{blocked}
		require.Contains(t, params.BackfillSearchQuery(false, false), clause, "in %s", mode)
	}
}

// With exactly eight players of whom two are apart, no match of the two is made.
func TestBlockList_EightWithABlockAreNoMatch(t *testing.T) {
	users, matches := blockQueue(t, slices.Repeat([]int{1}, 8), map[int][]int{0: {1}})
	for _, match := range matches {
		in := map[string]bool{}
		for _, e := range match {
			in[e.Presence.UserId] = true
		}
		require.False(t, in[users[0]] && in[users[1]], "a match of %d with both players", len(match))
	}
}
