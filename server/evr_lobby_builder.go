package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

const (
	// LobbyBuilder constants
	DefaultLatencyMapCapacity      = 100
	DefaultTeamMapCapacity         = 8
	MinEntrantsForMatch            = 2
	ReservationLifetimeSeconds     = 20
	ServerAllocationTimeoutSeconds = 60
	ServerAllocationRetrySeconds   = 5
	MatchListLimit                 = 500 // matches read by a list of game servers: idle servers and running matches together
	MatchListMinSize               = 1
	HighLatencyThresholdMs         = 100
	RTTRoundingInterval            = 20
	RTTRoundingOffset              = 10
	RTTSignificantDifferenceMs     = 50
	ServerRatingExcludeValue       = -999
	MatchAllocateLimit             = 500 // the same for an allocation: a free server past it is never found
	maxOtherRegions                = 5   // the regions named to a caller whose region no server has
	FailedPrepareLifetime          = time.Hour
)

// Builds the match after the matchmaker has created it
type LobbyBuilder struct {
	sync.Mutex
	logger *zap.Logger
	nk     runtime.NakamaModule

	sessionRegistry SessionRegistry
	matchRegistry   MatchRegistry
	tracker         Tracker
	metrics         Metrics

	building map[string]bool // the sessions whose match is being built (holdPlayers), under the builder's lock

	mapQueue          map[evr.Symbol][]evr.Symbol // map[mode][]level
	postMatchBackfill *PostMatchmakerBackfill
	skillBasedMM      *SkillBasedMatchmaker

	// Backfill coordination
	backfillStopCh    chan struct{} // Channel to stop periodic backfill
	backfillResetCh   chan struct{} // Channel to reset the periodic backfill timer
	backfillMu        sync.Mutex    // Protects backfillStopCh and backfillResetCh
	backfillRunningMu sync.Mutex    // Prevents concurrent backfill runs
}

func NewLobbyBuilder(logger *zap.Logger, nk runtime.NakamaModule, sessionRegistry SessionRegistry, matchRegistry MatchRegistry, tracker Tracker, metrics Metrics) *LobbyBuilder {
	logger = logger.With(zap.String("module", "lobby_builder"))

	lb := &LobbyBuilder{
		logger: logger,
		nk:     nk,

		sessionRegistry: sessionRegistry,
		matchRegistry:   matchRegistry,
		tracker:         tracker,
		metrics:         metrics,

		building: make(map[string]bool),
		mapQueue: make(map[evr.Symbol][]evr.Symbol),
	}

	// Create the post-matchmaker backfill handler
	lb.postMatchBackfill = NewPostMatchmakerBackfill(logger, nk, sessionRegistry, matchRegistry, tracker, metrics)

	return lb
}

// SetSkillBasedMatchmaker sets the skill-based matchmaker reference for accessing matchmaker results
func (b *LobbyBuilder) SetSkillBasedMatchmaker(sbmm *SkillBasedMatchmaker) {
	b.skillBasedMM = sbmm
	// Always start periodic backfill - it will check the setting on each run
	b.startPeriodicBackfill()
}

func (b *LobbyBuilder) handleMatchedEntries(entries [][]*MatchmakerEntry) {
	// One match after the other, in the order of the round. A match that finds no free game server goes on waiting for
	// one beside the others, and a match that fails takes no other with it.
	for _, entrants := range entries {
		waits, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			b.buildOrReinsert(entrants, sync.OnceFunc(func() { close(waits) }))
		}()
		select {
		case <-waits:
		case <-done:
		}
	}

	// After building matches, attempt post-matchmaker backfill if enabled
	// This runs immediately after matchmaker completes in addition to periodic backfill
	if ServiceSettings().Matchmaking.EnablePostMatchmakerBackfill && b.skillBasedMM != nil {
		// Reset the periodic timer since matchmaker just ran and will trigger backfill
		b.resetBackfillTimer()
		// Run backfill immediately after matchmaker (not a periodic run)
		go b.runPostMatchmakerBackfill(false)
	}
}

// buildOrReinsert builds one match of a round, or puts its players back into the matchmaker. onWait is called when the match
// has to wait for a game server.
func (b *LobbyBuilder) buildOrReinsert(entrants []*MatchmakerEntry, onWait func()) {
	// Save entrants before buildMatch may modify them in-place.
	saved := make([]*MatchmakerEntry, len(entrants))
	copy(saved, entrants)

	if _, err := b.buildMatch(b.logger, entrants, onWait); err != nil {
		b.logger.With(zap.Any("entries", entrants)).Error("Failed to build match", zap.Error(err))
		// Reinsert the matched entries back into the matchmaker so the
		// players aren't left in limbo — their tickets were already removed
		// from the index before handleMatchedEntries was called.
		if mm := globalMatchmaker.Load(); mm != nil {
			byTicket := make(map[string][]*MatchmakerEntry)
			for _, e := range saved {
				byTicket[e.Ticket] = append(byTicket[e.Ticket], e)
			}
			extracts := make([]*MatchmakerExtract, 0, len(byTicket))
			for ticket, entries := range byTicket {
				if !b.goesBack(mm, entries) {
					continue
				}
				presences := make([]*MatchmakerPresence, len(entries))
				for i, e := range entries {
					presences[i] = e.Presence
				}
				isParty := entries[0].PartyId != ""
				sid := entries[0].Presence.SessionId
				if isParty {
					sid = "" // party tickets use PartyId, not SessionID
				}
				// Use a wildcard query for reinserted tickets. The original
				// query is not stored on MatchmakerEntry — it is only on
				// MatchmakerIndex. The EVR processor applies game_mode,
				// division, and other filters downstream regardless.
				extracts = append(extracts, &MatchmakerExtract{
					Ticket:            ticket,
					Presences:         presences,
					SessionID:         sid,
					PartyId:           entries[0].PartyId,
					Query:             "*",
					MinCount:          2,
					MaxCount:          100,
					CountMultiple:     2,
					StringProperties:  entries[0].StringProperties,
					NumericProperties: entries[0].NumericProperties,
					Count:             len(entries),
					Intervals:         0, // reset so it gets a full lifetime
					CreatedAt:         time.Now().UTC().UnixNano(),
					Node:              entries[0].Presence.Node,
				})
			}
			if err := mm.Insert(extracts); err != nil {
				b.logger.Error("Failed to reinsert matchmaker entries after build failure", zap.Error(err))
			}
		}
	}
}

// holdPlayers marks the players of a match as being matched. It fails if one of them already is: a match can wait a minute
// for a game server while the searches of its players go on, so the next rounds make a match of the same players again, and
// each of those would take a game server too.
func (b *LobbyBuilder) holdPlayers(entrants []*MatchmakerEntry) error {
	b.Lock()
	defer b.Unlock()
	if slices.ContainsFunc(entrants, func(e *MatchmakerEntry) bool { return b.building[e.Presence.GetSessionId()] }) {
		return fmt.Errorf("a player is in another match that is being built")
	}
	for _, e := range entrants {
		b.building[e.Presence.GetSessionId()] = true
	}
	return nil
}

func (b *LobbyBuilder) releasePlayers(entrants []*MatchmakerEntry) {
	b.Lock()
	defer b.Unlock()
	for _, e := range entrants {
		delete(b.building, e.Presence.GetSessionId())
	}
}

// goesBack reports whether the ticket of a match that was not built is put back into the matchmaker: one of its players still
// searches, and none of them has another match being built or a newer ticket of their own search.
func (b *LobbyBuilder) goesBack(mm *LocalMatchmaker, players []*MatchmakerEntry) bool {
	b.Lock()
	defer b.Unlock()
	mm.Lock()
	defer mm.Unlock()
	searching := false
	stream := PresenceStream{Mode: StreamModeMatchmaking, Subject: uuid.FromStringOrNil(players[0].StringProperties["group_id"])}
	for _, p := range players {
		sid := p.Presence.GetSessionId()
		if b.building[sid] || len(mm.sessionTickets[sid]) > 0 {
			return false
		}
		searching = searching || b.tracker.GetLocalBySessionIDStreamUserID(uuid.FromStringOrNil(sid), stream, uuid.FromStringOrNil(p.Presence.GetUserId())) != nil
	}
	return searching
}

// startPeriodicBackfill starts a goroutine that periodically runs backfill
// This ensures backfill happens even when matchmaker doesn't have enough players to form matches
func (b *LobbyBuilder) startPeriodicBackfill() {
	// Check matchmaker first before creating channels to avoid leaking them
	matchmaker := globalMatchmaker.Load()
	if matchmaker == nil {
		b.logger.Warn("Global matchmaker not initialized, periodic backfill not started")
		return
	}

	b.backfillMu.Lock()
	// Stop any existing periodic backfill
	if b.backfillStopCh != nil {
		close(b.backfillStopCh)
	}
	b.backfillStopCh = make(chan struct{})
	b.backfillResetCh = make(chan struct{}, 1) // Buffered to avoid blocking
	stopCh := b.backfillStopCh
	resetCh := b.backfillResetCh
	b.backfillMu.Unlock()
	intervalSecs := matchmaker.config.GetMatchmaker().IntervalSec
	interval := time.Duration(intervalSecs) * time.Second

	b.logger.Info("Starting periodic backfill", zap.Duration("interval", interval))

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-stopCh:
				b.logger.Info("Stopping periodic backfill")
				return
			case <-resetCh:
				// Reset the ticker when backfill runs (from any trigger)
				ticker.Reset(interval)
			case <-ticker.C:
				// Check if backfill is enabled (allows runtime config changes)
				if !ServiceSettings().Matchmaking.EnablePostMatchmakerBackfill {
					continue
				}
				// Reset timer at the start so it doesn't pile up
				ticker.Reset(interval)
				// Run periodic backfill (isPeriodicRun=true filters to older tickets)
				b.runPostMatchmakerBackfill(true)
			}
		}
	}()
}

// resetBackfillTimer resets the periodic backfill timer
// Call this after backfill runs to avoid running again too soon
func (b *LobbyBuilder) resetBackfillTimer() {
	b.backfillMu.Lock()
	defer b.backfillMu.Unlock()
	if b.backfillResetCh != nil {
		select {
		case b.backfillResetCh <- struct{}{}:
		default:
			// Channel full, reset already pending
		}
	}
}

// runPostMatchmakerBackfill runs the post-matchmaker backfill process
// isPeriodicRun indicates this is a periodic run (not triggered by matchmaker completion)
// When isPeriodicRun is true, we filter to only process tickets that have been waiting
// for at least BackfillMinTicketAgeSecs to avoid poaching fresh tickets before matchmaker runs
func (b *LobbyBuilder) runPostMatchmakerBackfill(isPeriodicRun bool) {
	// Prevent concurrent backfill runs to avoid race conditions in team assignment
	// Multiple concurrent backfill runs could read the same match state and assign
	// multiple players to the same team, causing team imbalance (e.g., 5v5 in a 4v4 game)
	if !b.backfillRunningMu.TryLock() {
		return // Another backfill is already running
	}
	defer b.backfillRunningMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), BackfillProcessTimeout)
	defer cancel()

	logger := b.logger.With(
		zap.String("operation", "post_matchmaker_backfill"),
		zap.Bool("is_periodic_run", isPeriodicRun),
	)

	// If matchmaker is currently processing, skip this backfill run to avoid poaching
	// However, if it's been processing for too long (overloaded), run backfill anyway
	const maxMatchmakerProcessingTime = 30 * time.Second
	if b.skillBasedMM != nil && b.skillBasedMM.IsProcessing() {
		processingDuration := time.Since(b.skillBasedMM.GetLastProcessStart())
		if processingDuration < maxMatchmakerProcessingTime {
			logger.Debug("Matchmaker is currently processing, skipping backfill")
			return
		}
		logger.Warn("Matchmaker has been processing too long, running backfill anyway",
			zap.Duration("processing_duration", processingDuration))
	}

	// Get current tickets from the global matchmaker
	matchmaker := globalMatchmaker.Load()
	if matchmaker == nil {
		logger.Debug("Global matchmaker not initialized")
		return
	}

	extracts := matchmaker.Extract()
	if len(extracts) == 0 {
		return
	}

	logger.Debug("Got matchmaker tickets", zap.Int("count", len(extracts)))

	// Convert extracts to BackfillCandidates
	candidates := b.postMatchBackfill.ExtractCandidatesFromMatchmaker(extracts)
	if len(candidates) == 0 {
		logger.Debug("No valid candidates from matchmaker tickets")
		return
	}

	// For periodic runs, filter to only tickets that have been waiting at least 1 matchmaker interval
	// This prevents backfill from "poaching" tickets before matchmaker has a chance to process them
	if isPeriodicRun {
		// Minimum age is 1 matchmaker interval (use time-based fallback if matchmaker hasn't run yet)
		minAge := time.Duration(matchmaker.config.GetMatchmaker().IntervalSec) * time.Second

		filteredCandidates := make([]*BackfillCandidate, 0, len(candidates))
		for _, c := range candidates {
			// Accept candidate if either:
			// 1. Matchmaker has seen it at least once (Intervals >= 1), OR
			// 2. It's been waiting long enough (time-based fallback for when matchmaker never completes)
			ticketAge := time.Since(c.SubmissionTime)
			if c.Intervals >= 1 || ticketAge >= minAge {
				filteredCandidates = append(filteredCandidates, c)
			}
		}

		logger.Debug("Filtered candidates for periodic backfill",
			zap.Int("original_count", len(candidates)),
			zap.Int("filtered_count", len(filteredCandidates)),
			zap.Duration("min_age", minAge),
		)

		candidates = filteredCandidates

		if len(candidates) == 0 {
			logger.Debug("No candidates old enough for periodic backfill")
			return
		}
	}

	// Calculate reducing precision factor based on oldest ticket
	settings := ServiceSettings().Matchmaking
	reducingPrecisionFactor := 0.0

	if settings.ReducingPrecisionIntervalSecs > 0 {
		oldestSubmission := time.Now()
		for _, c := range candidates {
			if c.SubmissionTime.Before(oldestSubmission) {
				oldestSubmission = c.SubmissionTime
			}
		}

		waitTime := time.Since(oldestSubmission)
		interval := time.Duration(settings.ReducingPrecisionIntervalSecs) * time.Second
		maxCycles := float64(settings.ReducingPrecisionMaxCycles)

		if maxCycles > 0 && interval > 0 {
			cycles := float64(waitTime) / float64(interval)
			reducingPrecisionFactor = min(cycles/maxCycles, 1.0)
		}
	}

	logger.Info("Starting backfill process",
		zap.Int("candidates", len(candidates)),
		zap.Float64("reducing_precision_factor", reducingPrecisionFactor))

	// Proactively create new matches when >30 echo_arena players are waiting.
	if !ServiceSettings().Matchmaking.DisableArenaBackfill {
		b.createOverflowArenaMatches(logger, candidates)
	}

	// Process and execute backfill (combined to ensure accurate slot tracking)
	results, err := b.postMatchBackfill.ProcessAndExecuteBackfill(ctx, logger, candidates, reducingPrecisionFactor)
	if err != nil {
		if ctx.Err() != nil {
			logger.Warn("Post-matchmaker backfill timed out or cancelled", zap.Error(err), zap.Int("partial_results", len(results)))
		} else {
			logger.Error("Failed to process post-matchmaker backfill", zap.Error(err))
		}
		// Still report partial results if any succeeded before timeout
		if len(results) > 0 {
			logger.Info("Partially backfilled players before timeout/error", zap.Int("count", len(results)))
		}
		return
	}

	if len(results) == 0 {
		logger.Info("Backfill completed with no matches found")
		return
	}

	logger.Info("Backfill completed successfully", zap.Int("players_backfilled", len(results)))
}

// createOverflowArenaMatches proactively creates new echo_arena matches when at least
// 8 players are queued in the matchmaker (the minimum for one match). It creates
// floor(n/8) matches, batching exactly 8 entrants per match, grouped by guild
// (buildMatch requires a single group). Only ModeArenaPublic candidates are considered.
func (b *LobbyBuilder) createOverflowArenaMatches(logger *zap.Logger, candidates []*BackfillCandidate) {
	// Count total echo_arena entrants across all groups.
	total := 0
	for _, c := range candidates {
		if c.Mode == evr.ModeArenaPublic {
			total += len(c.Entries)
		}
	}
	if total < 8 {
		return
	}

	numMatches := total / 8 // floor(n/8)
	logger.Info("Overflow arena match creation triggered",
		zap.Int("total_arena_players", total),
		zap.Int("matches_to_create", numMatches),
	)

	// Group entries by GroupID — buildMatch requires all entrants to share a group.
	entriesByGroup := make(map[uuid.UUID][]*MatchmakerEntry)
	for _, c := range candidates {
		if c.Mode != evr.ModeArenaPublic {
			continue
		}
		entriesByGroup[c.GroupID] = append(entriesByGroup[c.GroupID], c.Entries...)
	}

	created := 0
	for groupID, entries := range entriesByGroup {
		for len(entries) >= 8 && created < numMatches {
			batch := entries[:8]
			entries = entries[8:]
			if _, err := b.buildMatch(logger, batch); err != nil {
				logger.Error("Failed to create overflow arena match",
					zap.String("group_id", groupID.String()),
					zap.Error(err))
				continue
			}
			created++
		}
		if created >= numMatches {
			break
		}
	}

	logger.Info("Overflow arena match creation complete",
		zap.Int("matches_created", created),
		zap.Int("target", numMatches),
	)
}

func (b *LobbyBuilder) extractLatenciesFromEntrants(entrants []*MatchmakerEntry) (map[string][][]float64, map[string]map[string]float64) {
	latenciesByTeamByExtIP := make(map[string][][]float64, DefaultLatencyMapCapacity)
	latenciesByPlayerByExtIP := make(map[string]map[string]float64, DefaultLatencyMapCapacity)

	for _, e := range entrants {

		// loop over the number props and get the latencies
		for k, v := range e.GetProperties() {
			if extIP, ok := strings.CutPrefix(k, RTTPropertyPrefix); ok {
				latenciesByTeamByExtIP[extIP] = append(latenciesByTeamByExtIP[extIP], []float64{v.(float64)})

				if _, ok := latenciesByPlayerByExtIP[extIP]; !ok {
					latenciesByPlayerByExtIP[extIP] = make(map[string]float64, DefaultTeamMapCapacity)
				}

				latenciesByPlayerByExtIP[extIP][e.Presence.UserId] = v.(float64)
			}
		}
	}

	return latenciesByTeamByExtIP, latenciesByPlayerByExtIP
}

// SortGameServerIPs sorts the game server IPs by latency, returning a slice of external IP addresses
func (b *LobbyBuilder) rankEndpointsByAverageLatency(entrants []*MatchmakerEntry) (map[string]int, map[string]map[string]float64) {

	latenciesByTeamByExtIP, latenciesByPlayerByExtIP := b.extractLatenciesFromEntrants(entrants)

	maxServerRTT := ServiceSettings().Matchmaking.MaxServerRTT

	meanRTTByExtIP := make(map[string]int, len(latenciesByTeamByExtIP))

	for extIP, latenciesByTeam := range latenciesByTeamByExtIP {
		// Calculate the mean and max RTT across the lobby
		var sum, maxLatency float64
		anyOverThreshold := false
		for _, teamLatencies := range latenciesByTeam {
			for _, latency := range teamLatencies {
				sum += latency
				if latency > maxLatency {
					maxLatency = latency
				}
				if maxServerRTT > 0 && int(latency) > maxServerRTT {
					anyOverThreshold = true
				}
			}
		}
		meanRTT := sum / float64(len(latenciesByTeam)) // over the players who have measured this server

		// If any party member exceeds the MaxServerRTT threshold, use the max RTT
		// instead of the mean. This prevents selecting a server that would pass for
		// most members but fail pre-join ping validation for the outlier.
		if anyOverThreshold {
			meanRTTByExtIP[extIP] = int(maxLatency)
		} else {
			meanRTTByExtIP[extIP] = int(meanRTT)
		}
	}

	return meanRTTByExtIP, latenciesByPlayerByExtIP
}

// SortGameServerIPs sorts the game server IPs by latency, returning a slice of external IP addresses
func (b *LobbyBuilder) rankEndpointsByServerScore(entrants []*MatchmakerEntry) []string {

	latenciesByTeamByExtIP, _ := b.extractLatenciesFromEntrants(entrants)

	scoresByExtIP := make(map[string]float64, len(latenciesByTeamByExtIP))

	for extIP, latenciesByTeam := range latenciesByTeamByExtIP {
		score := VRMLServerScore(latenciesByTeam, ServerScoreDefaultMinRTT, ServerScoreDefaultMaxRTT, ServerScoreDefaultThreshold, ServerScorePointsDistribution)
		scoresByExtIP[extIP] = score
	}

	// Sort the scored endpoints
	extIPs := make([]string, 0, len(scoresByExtIP))
	for k := range scoresByExtIP {
		extIPs = append(extIPs, k)
	}

	sort.SliceStable(extIPs, func(i, j int) bool {
		return scoresByExtIP[extIPs[i]] < scoresByExtIP[extIPs[j]]
	})

	return extIPs
}

func (b *LobbyBuilder) groupByTicket(entrants []*MatchmakerEntry) [][]*MatchmakerEntry {
	// Emit groups in first-seen ticket order so the result is deterministic;
	// ranging a map would order the groups randomly.
	indexByTicket := make(map[string]int, DefaultTeamMapCapacity)
	parties := make([][]*MatchmakerEntry, 0, DefaultTeamMapCapacity)
	for _, e := range entrants {
		t := e.GetTicket()
		if idx, ok := indexByTicket[t]; ok {
			parties[idx] = append(parties[idx], e)
			continue
		}
		indexByTicket[t] = len(parties)
		parties = append(parties, []*MatchmakerEntry{e})
	}
	return parties
}

type ticketTeamSlot struct {
	teamIndex int
	slotIndex int
}

func indexTicketTeamSlots(teams [2][]*MatchmakerEntry) map[string][]ticketTeamSlot {
	ticketSlots := make(map[string][]ticketTeamSlot, len(teams[0])+len(teams[1]))
	for teamIndex, team := range teams {
		for slotIndex, entry := range team {
			ticketSlots[entry.GetTicket()] = append(ticketSlots[entry.GetTicket()], ticketTeamSlot{
				teamIndex: teamIndex,
				slotIndex: slotIndex,
			})
		}
	}
	return ticketSlots
}

func repairSplitTicketTeams(logger *zap.Logger, teams [2][]*MatchmakerEntry) ([2][]*MatchmakerEntry, error) {
	if logger == nil {
		logger = zap.NewNop()
	}

	for {
		ticketSlots := indexTicketTeamSlots(teams)
		repairedAny := false

		for ticket, slots := range ticketSlots {
			if len(slots) <= 1 {
				continue
			}

			var counts [2]int
			for _, slot := range slots {
				counts[slot.teamIndex]++
			}
			if counts[0] == 0 || counts[1] == 0 {
				continue
			}

			targetTeam := 0
			if counts[1] > counts[0] {
				targetTeam = 1
			}
			sourceTeam := 1 - targetTeam

			misplacedSlots := make([]int, 0, counts[sourceTeam])
			for _, slot := range slots {
				if slot.teamIndex == sourceTeam {
					misplacedSlots = append(misplacedSlots, slot.slotIndex)
				}
			}

			soloSwapSlots := make([]int, 0, len(misplacedSlots))
			for slotIndex, entry := range teams[targetTeam] {
				if len(ticketSlots[entry.GetTicket()]) == 1 {
					soloSwapSlots = append(soloSwapSlots, slotIndex)
				}
			}

			if len(soloSwapSlots) < len(misplacedSlots) {
				logger.Warn("Split ticket cannot be repaired — no solos available to swap, accepting split",
					zap.String("ticket", ticket),
					zap.Int("misplaced", len(misplacedSlots)),
					zap.Int("team", targetTeam),
					zap.Int("solo_swaps_found", len(soloSwapSlots)))
				break
			}

			for i, sourceSlot := range misplacedSlots {
				targetSlot := soloSwapSlots[i]
				misplacedEntry := teams[sourceTeam][sourceSlot]
				swapEntry := teams[targetTeam][targetSlot]
				teams[sourceTeam][sourceSlot], teams[targetTeam][targetSlot] = swapEntry, misplacedEntry
				logger.Info("Repaired split party team assignment",
					zap.String("ticket", ticket),
					zap.Int("from_team", sourceTeam),
					zap.Int("to_team", targetTeam),
					zap.String("moved_session_id", misplacedEntry.Presence.GetSessionId()),
					zap.String("swapped_ticket", swapEntry.GetTicket()))
			}

			repairedAny = true
			break
		}

		if !repairedAny {
			return teams, nil
		}
	}
}

// buildMatch builds one match. onWait is called each time no game server is free for it, before the wait for one.
func (b *LobbyBuilder) buildMatch(logger *zap.Logger, entrants []*MatchmakerEntry, onWait ...func()) (matchID *MatchID, err error) {

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger = logger.With(zap.Int("entrants", len(entrants)))

	logger.Debug("Building match", zap.Any("entrants", entrants))

	if len(entrants) < MinEntrantsForMatch {
		return nil, fmt.Errorf("not enough entrants to build a match")
	}

	groupID, err := b.groupIDFromEntrants(entrants)
	if err != nil {
		return nil, fmt.Errorf("failed to determine group ID from entrants: %w", err)
	}
	if err := b.holdPlayers(entrants); err != nil {
		return nil, err
	}
	defer b.releasePlayers(entrants)

	// Divide the entrants into two equal-sized teams
	// The matchmaker returns balanced teams in the candidate array:
	// - First half (indices 0 : len(entrants)/2) = Team 0 (Blue)
	// - Second half (indices len(entrants)/2 : len(entrants)) = Team 1 (Orange)
	// We must preserve this assignment, not re-split arbitrarily.
	teamSize := len(entrants) / 2
	if teamSize*2 != len(entrants) {
		return nil, fmt.Errorf("entrants count must be even for team splitting, got %d", len(entrants))
	}

	teams := [2][]*MatchmakerEntry{
		entrants[:teamSize], // Blue team (first half)
		entrants[teamSize:], // Orange team (second half)
	}
	teams, err = repairSplitTicketTeams(logger, teams)
	if err != nil {
		return nil, fmt.Errorf("failed to repair team assignments: %w", err)
	}

	entrantPresences := make([]*EvrMatchPresence, 0, len(entrants))
	sessions := make([]Session, 0, len(entrants))
	for teamIndex, players := range teams {

		// Assign each player in the team to the match
		for _, entry := range players {

			session := b.sessionRegistry.Get(uuid.FromStringOrNil(entry.Presence.GetSessionId()))
			if session == nil {
				logger.Warn("Failed to get session from session registry", zap.String("sid", entry.Presence.GetSessionId()))
				continue
			}

			mu := entry.NumericProperties["rating_mu"]
			sigma := entry.NumericProperties["rating_sigma"]
			rating := NewRating(0, mu, sigma)

			query, ok := entry.StringProperties["query"]
			if !ok {
				query = ""
			}

			if entrant, err := EntrantPresenceFromSession(session, MatchIDFromStringOrNil(entry.GetPartyId()).UUID, teamIndex, rating, groupID.String(), 0, query); err != nil {
				logger.Error("Failed to create entrant presence", zap.String("sid", session.ID().String()), zap.Error(err))
				continue
			} else {
				sessions = append(sessions, session)
				entrantPresences = append(entrantPresences, entrant)
			}
		}
	}

	// gameServers := b.rankEndpointsByServerScore(entrants)
	meanRTTByExtIP, latenciesByPlayerByExtIP := b.rankEndpointsByAverageLatency(entrants)

	modestr, ok := entrants[0].StringProperties["game_mode"]
	if !ok {
		return nil, fmt.Errorf("missing mode property")
	}

	mode := evr.ToSymbol(modestr)

	settings := &MatchSettings{
		Mode:                mode,
		Level:               b.selectNextMap(mode),
		SpawnedBy:           SystemUserID,
		GroupID:             groupID,
		Reservations:        entrantPresences,
		ReservationLifetime: ReservationLifetimeSeconds * time.Second,
		StartTime:           time.Now().UTC(),
	}

	// Build union of all matched players' server blacklists so none of them
	// gets allocated to a server any one of them has blacklisted. Dedup by
	// userID so a user listed in multiple sessions is read only once.
	builderUserIDs := make([]string, 0, len(sessions))
	seenBuilderUsers := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		uid := session.UserID().String()
		if _, ok := seenBuilderUsers[uid]; ok {
			continue
		}
		seenBuilderUsers[uid] = struct{}{}
		builderUserIDs = append(builderUserIDs, uid)
	}
	var builderExcludeList []string
	if blSet := unionBlacklistedIPs(ctx, b.nk, builderUserIDs); len(blSet) > 0 {
		builderExcludeList = make([]string, 0, len(blSet))
		for ip := range blSet {
			builderExcludeList = append(builderExcludeList, ip)
		}
	}

	var label *MatchLabel
	timeout := time.After(ServerAllocationTimeoutSeconds * time.Second)
	queryAddon := ServiceSettings().Matchmaking.QueryAddons.LobbyBuilder
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout:
			return nil, ErrMatchmakingNoAvailableServers
		default:
		}
		label, err = LobbyGameServerAllocate(ctx, NewRuntimeGoLogger(logger), b.nk, []string{groupID.String()}, meanRTTByExtIP, settings, nil, true, false, queryAddon, builderExcludeList)
		if err != nil || label == nil {
			logger.Error("Failed to allocate game server.", zap.Error(err))
			for _, fn := range onWait {
				fn()
			}
			<-time.After(ServerAllocationRetrySeconds * time.Second)
			continue
		}
		break
	}

	// Update the entrant ping to the game server
	if label.GameServer == nil {
		return nil, fmt.Errorf("match label has no game server")
	}
	endpointID := EncodeEndpointID(label.GameServer.Endpoint.ExternalIP.String())
	for _, p := range entrantPresences {
		if endpointLatencies, ok := latenciesByPlayerByExtIP[endpointID]; ok && endpointLatencies != nil {
			if latency, ok := endpointLatencies[p.GetUserId()]; ok {
				p.PingMillis = int(latency)
			}
		}
	}

	serverSession := b.sessionRegistry.Get(label.GameServer.SessionID)
	if serverSession == nil {
		return nil, fmt.Errorf("failed to get server session")
	}

	successful := make([]*EvrMatchPresence, 0, len(entrants))
	errored := make([]*EvrMatchPresence, 0, len(entrants))
	wg := &sync.WaitGroup{}
	wg.Add(len(entrantPresences))

	erroredCh := make(chan *EvrMatchPresence, len(entrantPresences))
	succeededCh := make(chan *EvrMatchPresence, len(entrantPresences))

	for i, p := range entrantPresences {
		go func(session Session, p *EvrMatchPresence) {
			defer wg.Done()
			if p == nil {
				return
			}

			if err := LobbyJoinEntrants(logger, b.matchRegistry, b.tracker, session, serverSession, label, p); err != nil {
				logger.Error("Failed to join entrant to match", zap.String("mid", label.ID.UUID.String()), zap.String("uid", p.GetUserId()), zap.Error(err))
				erroredCh <- p
				return
			}

			succeededCh <- p

		}(sessions[i], p)
	}

	wg.Wait()

	close(erroredCh)
	close(succeededCh)

	for p := range erroredCh {
		errored = append(errored, p)
	}

	for p := range succeededCh {
		successful = append(successful, p)
		// The tickets the player's search added while the match waited for a game server: the next round is not to use them.
		if mm := globalMatchmaker.Load(); mm != nil {
			_ = mm.RemoveSessionAll(p.GetSessionId())
		}
	}

	tags := map[string]string{
		"mode":    label.Mode.String(),
		"level":   label.Level.String(),
		"groupID": label.GetGroupID().String(),
	}
	b.metrics.CustomCounter("lobby_join_match_made", tags, int64(len(successful)))
	b.metrics.CustomCounter("lobby_error_match_made", tags, int64(len(errored)))

	logger.Info("Match built.", zap.String("mid", label.ID.UUID.String()), zap.Any("teams", teams), zap.Any("successful", successful), zap.Any("errored", errored), zap.Any("game_server", label.GameServer))
	return &label.ID, nil
}

func (b *LobbyBuilder) groupIDFromEntrants(entrants []*MatchmakerEntry) (uuid.UUID, error) {

	var groupID string
	for _, e := range entrants {
		g, ok := e.StringProperties["group_id"]
		if !ok {
			return uuid.Nil, fmt.Errorf("entrant has no group_id")
		}
		if groupID == "" {
			groupID = g
			continue
		}
		if groupID != g {
			return uuid.Nil, fmt.Errorf("multiple group_ids found")
		}
	}
	return uuid.FromStringOrNil(groupID), nil
}

func (b *LobbyBuilder) selectNextMap(mode evr.Symbol) evr.Symbol {
	queue := b.mapQueue[mode]

	if _, ok := evr.LevelsByMode[mode]; !ok {
		return evr.LevelUnspecified
	} else if len(evr.LevelsByMode[mode]) == 1 {
		return evr.LevelsByMode[mode][0]
	}

	if len(queue) <= 1 {
		// Fill the queue with the available levels and shuffle.
		// math/rand is fine: level-queue ordering is non-security game logic.
		queue = append(queue, evr.LevelsByMode[mode]...)

		rand.Shuffle(len(queue), func(i, j int) {
			// leave the first (next) level in place
			if i == 0 || j == 0 {
				return
			}
			queue[i], queue[j] = queue[j], queue[i]
		})

		// If the first two levels are the same, move the first level to the end of the queue.
		if queue[0] == queue[1] {
			queue = append(queue[1:], queue[0])
		}
	}

	// Pop the first level from the queue
	b.mapQueue[mode] = queue[1:]

	return queue[0]
}

// CompactedFrequencySort sorts a slice of items by frequency and removes duplicates.
func CompactedFrequencySort[T comparable](s []T, desc bool) []T {
	s = s[:]
	// Create a map of the frequency of each item
	frequency := make(map[T]int, len(s))
	for _, item := range s {
		frequency[item]++
	}
	// Sort the items by frequency
	slices.SortStableFunc(s, func(a, b T) int {
		return frequency[a] - frequency[b]
	})
	if desc {
		slices.Reverse(s)
	}
	return slices.Compact(s)
}

// Wrapper for the matchRegistry.ListMatches function.
func LobbyList(ctx context.Context, nk runtime.NakamaModule, limit int, minSize int, maxSize int, query string) ([]*api.Match, error) {
	return nk.MatchList(ctx, limit, true, "", &minSize, &maxSize, query)
}

func LobbyGameServerList(ctx context.Context, nk runtime.NakamaModule, query string) ([]*MatchLabel, error) {
	limit := MatchListLimit
	minSize, maxSize := MatchListMinSize, MatchLobbyMaxSize // the game server counts as one.
	matches, err := LobbyList(ctx, nk, limit, minSize, maxSize, query)
	if err != nil {
		return nil, fmt.Errorf("failed to list matches: %w", err)
	}

	if len(matches) == 0 {
		return nil, ErrMatchmakingNoAvailableServers
	}

	labels := make([]*MatchLabel, 0, len(matches))
	for _, match := range matches {
		label := &MatchLabel{}
		if err := json.Unmarshal([]byte(match.GetLabel().GetValue()), label); err != nil {
			return nil, fmt.Errorf("failed to unmarshal match label: %w", err)
		}
		labels = append(labels, label)
	}
	return labels, nil
}

// serverExcluded reports whether a game server identified by its external IP or
// username appears in any of the supplied exclude lists. Used to honor both the
// global server-selection exclude list and the per-allocation blacklist union so
// a server blacklisted by any matched player is never selected.
func serverExcluded(extIP, username string, excludeLists ...[]string) bool {
	for _, list := range excludeLists {
		if slices.Contains(list, username) || slices.Contains(list, extIP) {
			return true
		}
	}
	return false
}

func LobbyGameServerAllocate(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, groupIDs []string, rttsByEndpoint map[string]int, settings *MatchSettings, regions []string, requireDefaultRegion bool, requireRegion bool, queryAddon string, additionalExcludeList []string) (*MatchLabel, error) {

	if len(groupIDs) == 0 {
		return nil, fmt.Errorf("no group IDs provided")
	}
	// Load the server ratings storage object
	globalSettings := ServiceSettings().Matchmaking

	qparts := []string{
		fmt.Sprintf("+label.broadcaster.group_ids:%s", Query.CreateMatchPattern(groupIDs)),
		queryAddon,
	}

	if requireDefaultRegion {
		qparts = append(qparts, "+label.broadcaster.region_codes:/(default)/")
	}

	if len(regions) > 0 {
		prefix := ""
		if requireRegion {
			prefix = "+"
		}

		qparts = append(qparts, fmt.Sprintf("%slabel.broadcaster.region_codes:%s", prefix, Query.CreateMatchPattern(regions)))
	}

	query := strings.Join(qparts, " ")

	// Create a set of regions for fast lookup
	regionSet := make(map[string]struct{}, len(regions))
	for _, region := range regions {
		regionSet[region] = struct{}{}
	}
	groupSet := make(map[string]struct{}, len(groupIDs))
	for _, groupID := range groupIDs {
		groupSet[groupID] = struct{}{}
	}

	// Get the list of matches
	matches, err := nk.MatchList(ctx, MatchAllocateLimit, true, "", nil, nil, query)
	if err != nil {
		return nil, fmt.Errorf("failed to find matches: %w", err)
	}

	if len(matches) == 0 {
		return nil, noServerFoundError(ctx, logger, nk, groupIDs, regions, requireDefaultRegion, requireRegion)
	}

	// Create a slice containing the match labels
	var (
		availableServers    = make([]*MatchLabel, 0, len(matches))
		activeCountByHostID = make(map[string]int, len(matches)) // by public address
	)
	for _, match := range matches {
		label := &MatchLabel{}
		if err := json.Unmarshal([]byte(match.GetLabel().GetValue()), label); err != nil {
			return nil, fmt.Errorf("failed to unmarshal match label: %w", err)
		}
		if label.GameServer == nil {
			continue
		}

		if label.LobbyType == UnassignedLobby {
			availableServers = append(availableServers, label)
		} else {
			activeCountByHostID[label.GameServer.Endpoint.GetPublicHostID()]++
		}
	}

	if len(availableServers) == 0 {
		return nil, noServerFoundError(ctx, logger, nk, groupIDs, regions, requireDefaultRegion, requireRegion)
	}

	indexes := make([]labelIndex, 0, len(availableServers))
	for _, label := range availableServers {
		extIP := label.GameServer.Endpoint.ExternalIP.String()
		hostID := label.GameServer.Endpoint.GetPublicHostID()

		if serverExcluded(extIP, label.GameServer.Username, globalSettings.ServerSelection.ExcludeList, additionalExcludeList) {
			continue
		}

		// A server that reports its installed levels must have the match's level.
		if !label.GameServer.CanHostLevel(settings.Level) {
			continue
		}

		regionMatch := false
		for _, region := range label.GameServer.RegionCodes {
			if region == RegionDefault {
				continue
			}
			if _, ok := regionSet[region]; ok {
				regionMatch = true
			}
		}

		rating, ok := globalSettings.ServerSelection.Ratings[extIP]
		if !ok {
			if rating, ok = globalSettings.ServerSelection.Ratings[label.GameServer.Username]; !ok {
				rating = 0
			}
		}

		// Skip servers with a rating of ServerRatingExcludeValue
		if rating == ServerRatingExcludeValue {
			continue
		}

		// Look up RTT using both raw IP and encoded endpoint ID for compatibility
		// (matchmaking properties use encoded IDs, direct client data uses raw IPs)
		endpointID := EncodeEndpointID(extIP)
		rtt := rttsByEndpoint[endpointID]
		if rtt == 0 {
			rtt = rttsByEndpoint[extIP]
		}
		if delta, ok := globalSettings.ServerSelection.RTTDelta[label.GameServer.Username]; ok {
			rtt += delta
		}
		if delta, ok := globalSettings.ServerSelection.RTTDelta[extIP]; ok {
			rtt += delta
		}

		isReachable := rttsByEndpoint[endpointID] != 0 || rttsByEndpoint[extIP] != 0
		isHighLatency := rtt > HighLatencyThresholdMs

		indexes = append(indexes, labelIndex{
			Label:             label,
			RTT:               (rtt + RTTRoundingOffset) / RTTRoundingInterval * RTTRoundingInterval,
			IsReachable:       isReachable,
			Rating:            rating,
			IsPriorityForMode: slices.Contains(label.GameServer.DesignatedModes, settings.Mode),
			ActiveCount:       activeCountByHostID[hostID],
			IsRegionMatch:     regionMatch,
			IsHighLatency:     isHighLatency,
			Preference:        countRequested(groupSet, label.GameServer.GroupIDs) + countRequested(regionSet, label.GameServer.RegionCodes),
			LastFailedPrepare: failedPrepares.last(label.ID, time.Now()),
		})
	}

	sortLabelIndexes(indexes)

	// Check if we have any servers in the requested region
	// Note: We iterate through all indexes (no early break) to count ALL matching servers
	// for accurate server count reporting in the fallback message
	hasRegionMatch := false
	serverCount := 0 // Count servers in requested region(s)
	for _, index := range indexes {
		if index.IsRegionMatch {
			hasRegionMatch = true
			serverCount++
		}
	}

	// If requireRegion is true, no region matches found, but we have other servers available,
	// return a special error with fallback information
	if requireRegion && len(regions) > 0 && !hasRegionMatch && len(indexes) > 0 {
		// Find the closest available server (first in sorted list)
		for _, index := range indexes {
			if index.Label.LobbyType == UnassignedLobby && index.IsReachable {
				// Get the region of the closest server
				// Prefer non-default regions, but fallback to "default" if none exist
				closestRegion := "default"
				if len(index.Label.GameServer.RegionCodes) > 0 {
					for _, r := range index.Label.GameServer.RegionCodes {
						if r != RegionDefault {
							closestRegion = r
							break
						}
					}
				}

				// Get the primary requested region code for display
				requestedRegionCode := "default"
				if len(regions) > 0 {
					requestedRegionCode = regions[0]
				}

				return nil, ErrMatchmakingNoServersInRegion{
					FallbackInfo: &RegionFallbackInfo{
						RequestedRegions:    regions,
						RequestedRegionCode: requestedRegionCode,
						ServerCount:         serverCount,
						ClosestServer:       index.Label,
						ClosestRegion:       closestRegion,
						ClosestLatencyMs:    index.RTT,
					},
				}
			}
		}
	}

	// Find the first available game server
	var label *MatchLabel
	attempts, invalidLevelFailures := 0, 0
	for _, index := range indexes {
		if index.Label.LobbyType != UnassignedLobby {
			continue
		}

		attempts++
		label, err = LobbyPrepareSession(ctx, nk, index.Label.ID, settings)
		if err != nil {
			failedPrepares.add(index.Label.ID, time.Now())
			logger.WithFields(map[string]any{
				"mid": index.Label.ID.UUID.String(),
				"err": err,
			}).Warn("Failed to prepare session")
			if strings.Contains(err.Error(), "bad request: invalid level") {
				invalidLevelFailures++
			}
			continue
		}

		return label, nil
	}

	// Only when every prepare attempt refused the level is the level the problem;
	// any other failure among them means a server could exist for it.
	if attempts > 0 && invalidLevelFailures == attempts {
		return nil, NewInvalidLevelError()
	}

	return nil, noServerFoundError(ctx, logger, nk, groupIDs, regions, requireDefaultRegion, requireRegion)
}

// noServerFoundError is the error of an allocation that found no server for its match: an ErrMatchmakingNoServerFound
// in a ServerFindFailed LobbyError. It lists the servers of the guild groups again, whatever their region, and counts
// them. When they cannot be listed it is ErrMatchmakingNoAvailableServers, which gives no reason.
func noServerFoundError(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, groupIDs, regions []string, requireDefaultRegion, requireRegion bool) error {
	query := fmt.Sprintf("+label.broadcaster.group_ids:%s", Query.CreateMatchPattern(groupIDs))
	matches, err := nk.MatchList(ctx, MatchAllocateLimit, true, "", nil, nil, query)
	if err != nil {
		logger.WithField("error", err).Warn("Failed to count the game servers of a failed allocation")
		return ErrMatchmakingNoAvailableServers
	}

	reason := ErrMatchmakingNoServerFound{DefaultPool: requireDefaultRegion, Guilds: len(groupIDs)}
	if requireRegion {
		reason.Regions = regions
	}
	others := make(map[string]int)
	for _, match := range matches {
		label := &MatchLabel{}
		if err := json.Unmarshal([]byte(match.GetLabel().GetValue()), label); err != nil || label.GameServer == nil {
			continue
		}
		reason.InGuilds++

		codes := label.GameServer.RegionCodes
		if requireDefaultRegion && !slices.Contains(codes, RegionDefault) {
			continue
		}
		if len(reason.Regions) > 0 && !slices.ContainsFunc(codes, func(code string) bool { return slices.Contains(reason.Regions, code) }) {
			// Only the codes of the server's place, as the region autocomplete shows: the others are its server ID and
			// the words its host typed.
			for _, code := range label.GameServer.LocationRegionCodes() {
				if code != "" && slices.Contains(codes, code) {
					others[code]++
				}
			}
			continue
		}
		reason.InRegion++
		if label.LobbyType == UnassignedLobby {
			reason.Free++
		}
	}

	if reason.NoneMatch() && len(others) > 0 {
		// The regions most of the servers have, first.
		names := slices.SortedFunc(maps.Keys(others), func(a, b string) int {
			return cmp.Or(cmp.Compare(others[b], others[a]), strings.Compare(a, b))
		})
		reason.OtherRegions = names[:min(len(names), maxOtherRegions)]
	}
	return NewLobbyErrorf(ServerFindFailed, "%w", reason)
}

type labelIndex struct {
	Label             *MatchLabel
	RTT               int
	IsReachable       bool
	Rating            float64
	IsHighLatency     bool
	IsPriorityForMode bool
	ActiveCount       int
	IsRegionMatch     bool
	Preference        int       // how many of the requested guilds and regions, "default" included, the server has
	LastFailedPrepare time.Time // zero if there is none
}

func sortLabelIndexes(labels []labelIndex) {
	// Sort the labels
	slices.SortStableFunc(labels, func(a, b labelIndex) int {

		// Sort by whether the server is reachable or not
		if a.IsReachable && !b.IsReachable {
			return -1
		}

		if !a.IsReachable && b.IsReachable {
			return 1
		}

		// Sort by whether the server is in the region
		if a.IsRegionMatch && !b.IsRegionMatch {
			return -1
		}
		if !a.IsRegionMatch && b.IsRegionMatch {
			return 1
		}

		// Sort by whether the server high latency
		if !a.IsHighLatency && b.IsHighLatency {
			return -1
		} else if a.IsHighLatency && !b.IsHighLatency {
			return 1
		}

		// Sort by the server rating
		if a.Rating > b.Rating {
			return -1
		}

		if a.Rating < b.Rating {
			return 1
		}

		// Sort by whether the server is a priority server
		if a.IsPriorityForMode && !b.IsPriorityForMode {
			return -1
		}
		if !a.IsPriorityForMode && b.IsPriorityForMode {
			return 1
		}

		// If there is a large difference in RTT, sort by RTT
		if math.Abs(float64(a.RTT-b.RTT)) > RTTSignificantDifferenceMs {
			if a.RTT < b.RTT {
				return -1
			}

			if a.RTT > b.RTT {
				return 1
			}
		}

		// Sort by the number of active game servers on the same public address
		if a.ActiveCount < b.ActiveCount {
			return -1
		}

		if a.ActiveCount > b.ActiveCount {
			return 1
		}

		// Sort by how many of the requested guilds and regions the server has
		if a.Preference > b.Preference {
			return -1
		}

		if a.Preference < b.Preference {
			return 1
		}

		// Sort by how long the server has waited for a match, the longest first
		return compareWaitingSince(a.waitingSince(), b.waitingSince())
	})
}

// waitingSince is when the match the server waits in was created, or zero if that is not known. A server that refused a
// match waits from then on, so that it is not the first to be tried at every allocation.
func (l labelIndex) waitingSince() time.Time {
	if l.Label == nil || l.Label.CreatedAt.IsZero() {
		return time.Time{}
	}
	if l.LastFailedPrepare.After(l.Label.CreatedAt) {
		return l.LastFailedPrepare
	}
	return l.Label.CreatedAt
}

// countRequested returns how many of the requested values a server has.
func countRequested[T any](requested map[string]struct{}, has []T) int {
	found := make(map[string]struct{}, len(has))
	for _, v := range has {
		s := fmt.Sprint(v)
		if _, ok := requested[s]; ok {
			found[s] = struct{}{}
		}
	}
	return len(found)
}

// failedPrepares has the parked matches whose prepare failed within FailedPrepareLifetime.
var failedPrepares = failedPrepareTimes{at: make(map[MatchID]time.Time)}

type failedPrepareTimes struct {
	sync.Mutex
	at map[MatchID]time.Time
}

// add records a failure, and forgets the ones that are too old.
func (f *failedPrepareTimes) add(id MatchID, now time.Time) {
	f.Lock()
	defer f.Unlock()
	for other, at := range f.at {
		if now.Sub(at) >= FailedPrepareLifetime {
			delete(f.at, other)
		}
	}
	f.at[id] = now
}

// last returns when the match last failed, or zero if it did not or that is too long ago.
func (f *failedPrepareTimes) last(id MatchID, now time.Time) time.Time {
	f.Lock()
	defer f.Unlock()
	at, ok := f.at[id]
	if !ok || now.Sub(at) >= FailedPrepareLifetime {
		return time.Time{}
	}
	return at
}

// compareWaitingSince orders the earlier time first, and an unknown one last.
func compareWaitingSince(a, b time.Time) int {
	switch {
	case a.IsZero() && b.IsZero():
		return 0
	case a.IsZero():
		return 1
	case b.IsZero():
		return -1
	default:
		return a.Compare(b)
	}
}
