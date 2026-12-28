package server

// Public combat lobbies are 5v5 (DefaultPublicCombatTeamSize = 5, PlayerLimit
// 10). The matchmaker ticket still forms 4v4 (min_team_size = max_team_size = 4),
// and backfill fills a match to 10. The ticket tests build the ticket properties
// with the real LobbySessionParameters.MatchmakingParameters and feed them to the
// real matchmaker processor, so they pin what a combat ticket actually asks for
// rather than a constant in isolation. The match tests prepare a match with the
// real signal and seat players through backfill's own search and the join gate.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

const combatFailsafeSeconds = 300

func combatTicketProperties(t *testing.T) map[string]float64 {
	t.Helper()
	p := &LobbySessionParameters{
		Mode:                 evr.ModeCombatPublic,
		GroupID:              uuid.Must(uuid.NewV4()),
		UserID:               uuid.Must(uuid.NewV4()),
		MatchmakingTimestamp: time.Now().UTC(),
		FailsafeTimeout:      combatFailsafeSeconds * time.Second,
		PartySize:            atomic.NewInt64(1),
		latencyHistory:       atomic.NewPointer(NewLatencyHistory()),
	}
	ticketParams := DefaultMatchmakerTicketConfigs[evr.ModeCombatPublic]
	_, _, numeric := p.MatchmakingParameters(&ticketParams)
	return numeric
}

func TestCombatTicket_IsFourVersusFour(t *testing.T) {
	numeric := combatTicketProperties(t)

	assert.Equal(t, 4.0, numeric["min_team_size"])
	assert.Equal(t, 4.0, numeric["max_team_size"])
}

func TestCombatTeamSize_IsFiveVersusFive(t *testing.T) {
	assert.Equal(t, 5, DefaultPublicCombatTeamSize)
	assert.Equal(t, 4, DefaultPublicArenaTeamSize, "arena stays 4v4")
	assert.Equal(t, 10, min(DefaultPublicCombatTeamSize*2, MatchLobbyMaxSize), "a combat match's PlayerLimit")
}

func TestCombatBackfillQuery_CapsAtTenPlayers(t *testing.T) {
	p := &LobbySessionParameters{
		Mode:                 evr.ModeCombatPublic,
		GroupID:              uuid.Must(uuid.NewV4()),
		MatchmakingTimestamp: time.Now().UTC(),
		PartySize:            atomic.NewInt64(1),
	}

	assert.Contains(t, p.BackfillSearchQuery(false, false), "+label.player_count:<=9", "room for one more: at most 9 already in")
}

// addCombatTickets submits n solo combat tickets carrying the properties a real
// combat ticket carries, aged waited.
func addCombatTickets(t *testing.T, matchmaker *LocalMatchmaker, n int, waited time.Duration) {
	t.Helper()
	numeric := combatTicketProperties(t)
	props := map[string]float64{
		"min_team_size":    numeric["min_team_size"],
		"max_team_size":    numeric["max_team_size"],
		"failsafe_timeout": numeric["failsafe_timeout"],
		"count_multiple":   numeric["count_multiple"],
		"max_count":        numeric["max_count"],
		"timestamp":        float64(time.Now().UTC().Add(-waited).Unix()),
	}
	for i := range n {
		addIntegrationProcessorTicketWithProps(t, matchmaker, fmt.Sprintf("combat4v4-%d-%02d", n, i),
			map[string]string{"game_mode": evr.ModeCombatPublic.String()}, props)
	}
}

func TestCombatMatchmaking_UndersizedUntilFailsafe(t *testing.T) {
	for _, n := range []int{2, 4, 6} {
		t.Run(fmt.Sprintf("%d players", n), func(t *testing.T) {
			logger := loggerForTest(t)

			// Fresh tickets: fewer than 8 players is undersized and must wait.
			matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
			defer cleanup()
			wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))
			addCombatTickets(t, matchmaker, n, 0)
			matched, _ := runProcessorCycle(matchmaker)
			require.Empty(t, matched, "%d combat players form no match before the failsafe timeout", n)

			// Oldest ticket past failsafe_timeout: the undersized match is allowed.
			matchmaker2, cleanup2 := createProcessorTestMatchmaker(t, logger)
			defer cleanup2()
			wireEvrProcessor(matchmaker2, NewRuntimeGoLogger(logger))
			addCombatTickets(t, matchmaker2, n, (combatFailsafeSeconds+100)*time.Second)
			matched, _ = runProcessorCycle(matchmaker2)
			require.Len(t, matched, 1, "%d combat players form a match once failsafe_timeout has passed", n)
			assert.Len(t, matched[0], n)
		})
	}
}

func TestCombatMatchmaking_EightFormsImmediately(t *testing.T) {
	logger := loggerForTest(t)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
	defer cleanup()
	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))
	addCombatTickets(t, matchmaker, 8, 0)

	matched, _ := runProcessorCycle(matchmaker)

	require.Len(t, matched, 1)
	assert.Len(t, matched[0], 8)
}

func TestCombatMatchmaking_TenIsNotFormed(t *testing.T) {
	logger := loggerForTest(t)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
	defer cleanup()
	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))
	addCombatTickets(t, matchmaker, 10, 0)

	matched, _ := runProcessorCycle(matchmaker)

	require.Len(t, matched, 1, "8 of the 10 form a match; the other 2 are undersized and keep waiting")
	assert.Len(t, matched[0], 8, "max is 8")
}

// newPreparedMatch is a match prepared for the mode by the real signal, with 4 against 4 in it.
func newPreparedMatch(t *testing.T, mode evr.Symbol, features ...string) *keptSeatMatch {
	t.Helper()
	k := newKeptSeatMatch(t, mode, features...)
	k.state.LobbyType = UnassignedLobby
	signal := NewSignalEnvelope("", SignalPrepareSession, MatchSettings{Mode: mode, StartTime: time.Now()}).String()
	state, result := k.m.MatchSignal(context.Background(), k.logger, openStubMembershipDB(t, false), k.nk, &reconnectTestDispatcher{}, k.tick, k.state, signal)
	response := SignalResponse{}
	require.NoError(t, json.Unmarshal([]byte(result), &response))
	require.True(t, response.Success, response.Message)
	k.state = state.(*MatchLabel)
	return k
}

// seat empties the match and seats that many players on each team through the join gate.
func (k *keptSeatMatch) seat(blue, orange int) {
	k.Helper()
	clear(k.state.presenceMap)
	k.state.rebuildCache()
	for i := range blue + orange {
		role := evr.TeamBlue
		if i >= blue {
			role = evr.TeamOrange
		}
		allowed, reason := k.join(NewJoinMetadata(keptSeatPlayer(100+i, role)))
		require.True(k, allowed, reason)
	}
}

// joinParty has a party join together, the leader on the team, and returns how many are then on blue, on orange, and watching.
func (k *keptSeatMatch) joinParty(size, leaderTeam int) [3]int {
	k.Helper()
	party := &EntrantMetadata{Presence: keptSeatPlayer(20, leaderTeam)}
	for i := 1; i < size; i++ {
		party.Reservations = append(party.Reservations, keptSeatPlayer(20+i, evr.TeamUnassigned))
	}
	allowed, reason := k.join(party)
	require.True(k, allowed, reason)
	return [3]int{k.state.CommittedRoleCount(evr.TeamBlue), k.state.CommittedRoleCount(evr.TeamOrange), k.state.CommittedRoleCount(evr.TeamSpectator)}
}

// backfill offers the match to one player waiting in the queue, and returns the team they were seated on.
func (k *keptSeatMatch) backfill(player int) (team int, seated bool) {
	k.Helper()
	nk := &RuntimeGoNakamaModule{matchRegistry: &keptSeatRegistry{match: k}}
	b := NewPostMatchmakerBackfill(zap.NewNop(), nk, nil, nil, nil, nil)
	matches, err := b.GetBackfillMatches(context.Background(), uuid.Nil, k.state.Mode)
	require.NoError(k, err)
	bctx := &backfillContext{now: time.Now()}
	candidate := combatPartyCandidate(1, k.state.GameServer.Endpoint.GetExternalIP())
	candidate.Mode = k.state.Mode
	_, err = b.placeGroupCandidates(context.Background(), zap.NewNop(), []*preparedBackfillCandidate{candidate}, b.prepareMatches(matches, bctx), bctx, "",
		func(_ context.Context, _ *zap.Logger, r *BackfillResult, _ []Session, _ string) int {
			allowed, reason := k.join(NewJoinMetadata(keptSeatPlayer(player, r.Team)))
			require.True(k, allowed, reason)
			team, seated = r.Team, true
			return 1
		})
	require.NoError(k, err)
	return team, seated
}

// requireFull checks that nobody else gets in: not by backfill, and not by joining, whatever the team.
func (k *keptSeatMatch) requireFull() {
	k.Helper()
	require.Zero(k, k.state.OpenPlayerSlots())
	require.False(k, combatHasOpenSlots([]*MatchLabelMeta{{State: k.state}}), "what holds back a new combat match")
	_, seated := k.backfill(50)
	require.False(k, seated, "a full match was offered")
	for _, role := range []int{evr.TeamBlue, evr.TeamOrange, evr.TeamUnassigned} {
		allowed, reason := k.join(NewJoinMetadata(keptSeatPlayer(51, role)))
		require.False(k, allowed, "role %d", role)
		require.Equal(k, ErrJoinRejectReasonLobbyFull.Error(), reason)
	}
}

func TestPrepareSession_TeamSizeAndPlayerLimit(t *testing.T) {
	for mode, want := range map[evr.Symbol][2]int{
		evr.ModeCombatPublic:  {5, 10},
		evr.ModeArenaPublic:   {4, 8},
		evr.ModeArenaPublicAI: {4, 8},
		evr.ModeCombatPrivate: {16, 16},
		evr.ModeArenaPrivate:  {16, 16},
		evr.ModeSocialPublic:  {12, 12},
	} {
		k := newPreparedMatch(t, mode)
		assert.Equal(t, want, [2]int{k.state.TeamSize, k.state.PlayerLimit}, "mode %s", mode)
	}
}

func TestPublicCombat_BackfillFillsTheFifthSeats(t *testing.T) {
	k := newPreparedMatch(t, evr.ModeCombatPublic)
	require.Equal(t, 2, k.state.OpenPlayerSlots())
	require.False(t, combatHasOpenSlots([]*MatchLabelMeta{{State: k.state}}), "a 4v4 holds back no new match")

	team, seated := k.backfill(8)
	require.True(t, seated, "the ninth player")
	require.Equal(t, evr.TeamBlue, team)
	team, seated = k.backfill(9)
	require.True(t, seated, "the tenth player")
	require.Equal(t, evr.TeamOrange, team, "the smaller team first")

	require.Equal(t, 5, k.state.RoleCount(evr.TeamBlue))
	require.Equal(t, 5, k.state.RoleCount(evr.TeamOrange))
	k.requireFull()
}

func TestPublicArena_IsFullAtEight(t *testing.T) {
	newPreparedMatch(t, evr.ModeArenaPublic).requireFull()
}

// The seat of a player the game server still has is one of the ten.
func TestPublicCombat_KeptSeatIsOneOfTheTen(t *testing.T) {
	k := newPreparedMatch(t, evr.ModeCombatPublic, FeatureResumeMatch)
	k.loseConnection()
	k.expire()
	require.Equal(t, 2, k.state.OpenPlayerSlots())
	for i := range 2 {
		_, seated := k.backfill(8 + i)
		require.True(t, seated)
	}
	require.Equal(t, 5, k.state.CommittedRoleCount(evr.TeamBlue))
	require.Equal(t, 5, k.state.CommittedRoleCount(evr.TeamOrange))
	k.requireFull()

	allowed, reason := k.comeBack()
	require.True(t, allowed, reason)
}

// A party too big for the matchmaker has a match of its own: four on the leader's team, then the other team, and the
// fifth seats only for a party of nine or ten.
func TestPublicCombat_PartySeats(t *testing.T) {
	for size, want := range map[int][3]int{5: {4, 1, 0}, 6: {4, 2, 0}, 7: {4, 3, 0}, 8: {4, 4, 0}, 9: {5, 4, 0}, 10: {5, 5, 0}} {
		k := newPreparedMatch(t, evr.ModeCombatPublic)
		k.seat(0, 0)
		assert.Equal(t, want, k.joinParty(size, evr.TeamBlue), "party of %d: blue, orange, watching", size)
	}
}

func TestPublicCombat_PartyJoinsARunningMatch(t *testing.T) {
	for _, tt := range []struct {
		name                string
		blue, orange, party int
		leaderTeam          int
		want                [3]int
	}{
		{"a pair on 3v3 stays together", 3, 3, 2, evr.TeamBlue, [3]int{5, 3, 0}},
		{"a pair on 4v3 stays together", 4, 3, 2, evr.TeamOrange, [3]int{4, 5, 0}},
		{"three on 2v2 stay together", 2, 2, 3, evr.TeamBlue, [3]int{5, 2, 0}},
		{"four on 1v1 stay together", 1, 1, 4, evr.TeamBlue, [3]int{5, 1, 0}},
		{"five on 0v3 even it", 0, 3, 5, evr.TeamBlue, [3]int{4, 4, 0}},
		{"six on 0v4 all play", 0, 4, 6, evr.TeamBlue, [3]int{5, 5, 0}},
	} {
		k := newPreparedMatch(t, evr.ModeCombatPublic)
		k.seat(tt.blue, tt.orange)
		assert.Equal(t, tt.want, k.joinParty(tt.party, tt.leaderTeam), "%s: blue, orange, watching", tt.name)
	}
}

// matchmake queues that many solo players beside the match, and returns the sizes of the new matches made for them.
func (k *keptSeatMatch) matchmake(players int) string {
	k.Helper()
	nk := &RuntimeGoNakamaModule{matchRegistry: &keptSeatRegistry{match: k}, metrics: &testMetrics{}}
	var entries []runtime.MatchmakerEntry
	for _, e := range combatSolos(make([]float64, players)...) {
		e.Properties["game_mode"] = k.state.Mode.String()
		entries = append(entries, e)
	}
	return matchSizes(NewSkillBasedMatchmaker().EvrMatchmakerFn(context.Background(), NewRuntimeGoLogger(zap.NewNop()), nil, nk, entries))
}

// A combat match short of 4v4 is filled before a new one is made. The fifth seats of a 4v4 are not waited for.
func TestPublicCombat_NewMatchBesideARunningOne(t *testing.T) {
	for _, tt := range []struct {
		blue, orange int
		want         string
	}{
		{3, 3, "[]"},
		{4, 3, "[]"},
		{5, 2, "[]"},
		{4, 4, "[8]"},
		{5, 4, "[8]"},
		{5, 5, "[8]"},
	} {
		k := newPreparedMatch(t, evr.ModeCombatPublic)
		k.seat(tt.blue, tt.orange)
		assert.Equal(t, tt.want, k.matchmake(8), "eight queued beside %dv%d", tt.blue, tt.orange)
	}
}

func TestPublicCombat_OnePlayerStillJoinsA4v4(t *testing.T) {
	k := newPreparedMatch(t, evr.ModeCombatPublic)
	require.Equal(t, "[]", k.matchmake(1))
	_, seated := k.backfill(8)
	require.True(t, seated)
	require.Equal(t, 5, k.state.RoleCount(evr.TeamBlue))
	require.Equal(t, 4, k.state.RoleCount(evr.TeamOrange))
}

// Arena never holds back a new match, however many seats a running one has.
func TestPublicArena_NewMatchBesideARunningOne(t *testing.T) {
	for _, seats := range [][2]int{{1, 1}, {3, 3}, {4, 3}, {4, 4}} {
		k := newPreparedMatch(t, evr.ModeArenaPublic)
		k.seat(seats[0], seats[1])
		assert.Equal(t, "[8]", k.matchmake(8), "eight queued beside %dv%d", seats[0], seats[1])
	}
}
