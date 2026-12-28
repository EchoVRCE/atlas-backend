package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

const (
	// preJoinPingMaxAge is how recent a latency entry must be to skip re-pinging.
	preJoinPingMaxAge = 5 * time.Minute
	// preJoinPingTimeout is the maximum time to wait for a ping response.
	preJoinPingTimeout = 5 * time.Second
	// preJoinPingRTTMax is the RTT ceiling sent in the ping request.
	preJoinPingRTTMax = 250
)

// ErrPreJoinPingFailed is returned by validatePreJoinPing when one or more
// party members cannot reach the target game server within the RTT threshold.
// Callers that iterate over candidate servers should treat this as "skip and
// try the next server" rather than a fatal error.
var ErrPreJoinPingFailed = errors.New("pre-join ping validation failed")

// preJoinPingWaiters tracks pending pre-join ping validations: per session, the
// channel of each check that waits for a ping response, oldest first. Two checks
// can wait for one player (a party leader's join and the member's own); each
// sends its own request.
var preJoinPingWaiters = struct {
	sync.Mutex
	bySession map[uuid.UUID][]chan struct{}
}{bySession: make(map[uuid.UUID][]chan struct{})}

// registerPreJoinPingWaiter registers a channel that will be signaled when the
// given session sends a LobbyPingResponse.
func registerPreJoinPingWaiter(sessionID uuid.UUID) chan struct{} {
	ch := make(chan struct{}, 1)
	preJoinPingWaiters.Lock()
	defer preJoinPingWaiters.Unlock()
	preJoinPingWaiters.bySession[sessionID] = append(preJoinPingWaiters.bySession[sessionID], ch)
	return ch
}

// notifyPreJoinPingWaiter signals the waiters for the given session, if any.
// Called from lobbyPingResponse after updating the latency history. It returns
// true if a waiter was registered and signalled. The response answers the oldest
// waiter's request: its channel is closed and it is done. The others are sent a
// value, as the response may cover their server too, and stay registered.
func notifyPreJoinPingWaiter(sessionID uuid.UUID) bool {
	preJoinPingWaiters.Lock()
	defer preJoinPingWaiters.Unlock()
	waiters := preJoinPingWaiters.bySession[sessionID]
	if len(waiters) == 0 {
		return false
	}
	for _, ch := range waiters[1:] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	close(waiters[0])
	storePreJoinPingWaiters(sessionID, waiters[1:])
	return true
}

// cleanupPreJoinPingWaiter removes waiter registrations without signaling: the
// given ones, or all of the session's when none is given.
func cleanupPreJoinPingWaiter(sessionID uuid.UUID, done ...chan struct{}) {
	preJoinPingWaiters.Lock()
	defer preJoinPingWaiters.Unlock()
	storePreJoinPingWaiters(sessionID, slices.DeleteFunc(preJoinPingWaiters.bySession[sessionID], func(ch chan struct{}) bool {
		return len(done) == 0 || slices.Contains(done, ch)
	}))
}

// storePreJoinPingWaiters sets the session's waiters; the caller holds the lock.
func storePreJoinPingWaiters(sessionID uuid.UUID, waiters []chan struct{}) {
	if len(waiters) == 0 {
		delete(preJoinPingWaiters.bySession, sessionID)
		return
	}
	preJoinPingWaiters.bySession[sessionID] = waiters
}

// prewarmEntrantPings sends a single ping request covering all provided
// endpoints to each entrant that lacks recent latency data for any of them,
// then waits for responses. After this returns, validatePreJoinPing can
// evaluate each endpoint from cache without issuing per-lobby ping round-trips.
func (p *EvrPipeline) prewarmEntrantPings(ctx context.Context, logger *zap.Logger, entrants []*EvrMatchPresence, endpoints []evr.Endpoint) {
	if len(endpoints) == 0 {
		return
	}

	settings := ServiceSettings()
	if settings == nil || !settings.Matchmaking.RequiresPreMatchPing() {
		return
	}

	cutoff := time.Now().Add(-preJoinPingMaxAge)

	type waiterEntry struct {
		sessionID uuid.UUID
		ch        chan struct{}
	}
	waiters := make([]waiterEntry, 0, len(entrants))

	for _, ent := range entrants {
		if ent.ReservationOnly {
			continue
		}

		sess := p.nk.sessionRegistry.Get(ent.SessionID)
		if sess == nil {
			continue
		}

		params, ok := LoadParams(sess.Context())
		if !ok {
			continue
		}

		lh := params.latencyHistory.Load()
		if lh == nil {
			lh = NewLatencyHistory()
		}

		// Only ping endpoints this entrant lacks fresh data for.
		var missing []evr.Endpoint
		for _, ep := range endpoints {
			extIP := ep.GetExternalIP()
			if extIP == "" {
				continue
			}
			entry, found := lh.LatestEntry(extIP)
			if !found || !entry.Timestamp.After(cutoff) {
				missing = append(missing, ep)
			}
		}

		if len(missing) == 0 {
			continue
		}

		ch := registerPreJoinPingWaiter(ent.SessionID)
		if err := SendEVRMessages(sess, true, evr.NewLobbyPingRequest(preJoinPingRTTMax, missing)); err != nil {
			cleanupPreJoinPingWaiter(ent.SessionID, ch)
			logger.Warn("Failed to send pre-warm ping request",
				zap.String("uid", ent.UserID.String()),
				zap.Error(err))
			continue
		}
		waiters = append(waiters, waiterEntry{sessionID: ent.SessionID, ch: ch})
	}

	if len(waiters) == 0 {
		return
	}

	// Wait for all entrants to respond (or timeout) before returning.
	var wg sync.WaitGroup
	for _, w := range waiters {
		wg.Add(1)
		go func(w waiterEntry) {
			defer wg.Done()
			defer cleanupPreJoinPingWaiter(w.sessionID, w.ch)
			timer := time.NewTimer(preJoinPingTimeout)
			defer timer.Stop()
			select {
			case <-w.ch:
			case <-timer.C:
				logger.Debug("Pre-warm ping timed out", zap.String("sid", w.sessionID.String()))
			case <-ctx.Done():
			}
		}(w)
	}
	wg.Wait()
}

// preJoinPingResult captures the outcome of a single party member's ping validation.
type preJoinPingResult struct {
	UserID    uuid.UUID
	SessionID uuid.UUID
	Username  string
	RTT       int  // milliseconds; 0 means no data / timeout
	Cached    bool // true if the entry was already cached (no ping needed)
	Err       error
}

// validatePreJoinPing checks that all entrants have recent good latency data for
// the target game server endpoint. If any member lacks a recent entry, a ping
// request is sent and the function waits for the response.
//
// Returns nil if all entrants pass, or an error describing which entrants failed.
// On failure the caller is responsible for erroring the entire party.
func (p *EvrPipeline) validatePreJoinPing(
	ctx context.Context,
	logger *zap.Logger,
	label *MatchLabel,
	entrants []*EvrMatchPresence,
) error {
	settings := ServiceSettings()
	if settings == nil || !settings.Matchmaking.RequiresPreMatchPing() {
		return nil
	}

	if label.GameServer == nil {
		return nil
	}
	endpoint := label.GameServer.Endpoint
	if !endpoint.IsValid() {
		logger.Warn("Game server endpoint invalid, skipping pre-join ping")
		return nil
	}

	extIP := endpoint.GetExternalIP()
	maxRTT := settings.Matchmaking.MaxServerRTT
	if maxRTT <= 0 {
		maxRTT = 180
	}

	// Spectators and private lobbies need reachability only — high RTT is fine.
	// Only completely unreachable servers (timeout/no-response) block them.
	relaxRTT := isPrivateMatch(label.Mode)
	if !relaxRTT {
		for _, ent := range entrants {
			if ent.IsSpectator() {
				relaxRTT = true
				break
			}
		}
	}

	cutoff := time.Now().Add(-preJoinPingMaxAge)

	type memberCheck struct {
		presence *EvrMatchPresence
		session  Session
		history  *LatencyHistory
	}

	// Gather sessions and latency histories for the entrants that are joining.
	// A reservation placeholder is a party member who has not started their own
	// find; if they are online without being in a match they never answer the
	// ping, and counting them failed the check for every member who was joining
	// (#714). Their own join runs this check for them.
	checks := make([]memberCheck, 0, len(entrants))
	for _, ent := range entrants {
		if ent.ReservationOnly {
			continue
		}
		sess := p.nk.sessionRegistry.Get(ent.SessionID)
		if sess == nil {
			// Session gone; skip (will fail at join attempt anyway).
			continue
		}

		params, ok := LoadParams(sess.Context())
		if !ok {
			continue
		}

		lh := params.latencyHistory.Load()
		if lh == nil {
			lh = NewLatencyHistory()
		}

		checks = append(checks, memberCheck{
			presence: ent,
			session:  sess,
			history:  lh,
		})
	}

	if len(checks) == 0 {
		return nil
	}

	// Phase 1: identify which members need a ping.
	type needsPing struct {
		memberCheck
		waiter chan struct{}
		sentAt time.Time
	}

	var pending []needsPing

	for _, mc := range checks {
		entry, found := mc.history.LatestEntry(extIP)
		if found && entry.Timestamp.After(cutoff) {
			if relaxRTT {
				// Spectators and private lobbies: any recent ping proves reachability.
				continue
			}
			if int(entry.RTT.Milliseconds()) <= maxRTT {
				// Recent good entry exists; skip.
				continue
			}
		}
		pending = append(pending, needsPing{memberCheck: mc})
	}

	if len(pending) == 0 {
		// All members have recent good latency data.
		return nil
	}

	// Phase 2: send ping requests and register waiters.
	for i := range pending {
		np := &pending[i]
		np.waiter = registerPreJoinPingWaiter(np.presence.SessionID)
		if err := SendEVRMessages(np.session, true, evr.NewLobbyPingRequest(preJoinPingRTTMax, []evr.Endpoint{endpoint})); err != nil {
			cleanupPreJoinPingWaiter(np.presence.SessionID, np.waiter)
			np.waiter = nil
			logger.Warn("Failed to send pre-join ping request",
				zap.String("uid", np.presence.UserID.String()),
				zap.String("sid", np.presence.SessionID.String()),
				zap.Error(err))
		} else {
			np.sentAt = time.Now()
			logger.Info("Pre-join ping sent",
				zap.String("uid", np.presence.UserID.String()),
				zap.String("sid", np.presence.SessionID.String()),
				zap.String("mid", label.ID.UUID.String()),
				zap.String("endpoint", endpoint.String()),
				zap.Int64("timeout_ms", preJoinPingTimeout.Milliseconds()),
			)
		}
	}

	// Phase 3: wait for responses concurrently.
	results := make([]preJoinPingResult, len(pending))
	var wg sync.WaitGroup

	for i := range pending {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			np := &pending[idx]
			result := &results[idx]
			result.UserID = np.presence.UserID
			result.SessionID = np.presence.SessionID
			result.Username = np.presence.Username

			if np.waiter == nil {
				result.Err = fmt.Errorf("failed to send ping request")
				return
			}

			defer cleanupPreJoinPingWaiter(np.presence.SessionID, np.waiter)

			timer := time.NewTimer(preJoinPingTimeout)
			defer timer.Stop()

		wait:
			select {
			case _, notOurs := <-np.waiter:
				// Ping response received. Re-load the latency history from
				// the session in case the pointer was swapped since we cached it.
				history := np.history
				if params, ok := LoadParams(np.session.Context()); ok {
					if fresh := params.latencyHistory.Load(); fresh != nil {
						history = fresh
					}
				}
				entry, found := history.LatestEntry(extIP)
				if notOurs && (!found || entry.Timestamp.Before(np.sentAt)) {
					goto wait // it answered another check and says nothing of this server
				}
				rttMs := 0
				if found {
					rttMs = int(entry.RTT.Milliseconds())
				}
				logger.Info("Pre-join ping answered",
					zap.String("uid", np.presence.UserID.String()),
					zap.String("sid", np.presence.SessionID.String()),
					zap.String("mid", label.ID.UUID.String()),
					zap.Int64("elapsed_ms", time.Since(np.sentAt).Milliseconds()),
					zap.Int64("rtt_ms", int64(rttMs)),
					zap.Bool("over_max", rttMs > maxRTT),
				)
				if !found {
					result.Err = fmt.Errorf("no latency data after ping response")
					return
				}
				result.RTT = rttMs
				if result.RTT > maxRTT && !relaxRTT {
					result.Err = fmt.Errorf("RTT %dms exceeds max %dms", result.RTT, maxRTT)
				}
			case <-timer.C:
				logger.Warn("Pre-join ping timed out",
					zap.String("uid", np.presence.UserID.String()),
					zap.String("sid", np.presence.SessionID.String()),
					zap.String("mid", label.ID.UUID.String()),
					zap.Int64("elapsed_ms", time.Since(np.sentAt).Milliseconds()),
				)
				result.Err = fmt.Errorf("ping response timed out after %s", preJoinPingTimeout)
			case <-ctx.Done():
				result.Err = fmt.Errorf("context canceled: %w", ctx.Err())
			}
		}(i)
	}

	wg.Wait()

	// Phase 4: check results — if ANY member failed, error the entire party.
	var failures []preJoinPingResult
	for _, r := range results {
		if r.Err != nil {
			failures = append(failures, r)
		}
	}

	if len(failures) == 0 {
		return nil
	}

	// Build detailed error info for logging.
	groupID := ""
	if label.GroupID != nil {
		groupID = label.GroupID.String()
	}

	failureDetails := make([]string, 0, len(failures))
	for _, f := range failures {
		failureDetails = append(failureDetails, fmt.Sprintf("%s (uid=%s, sid=%s): %v", EscapeDiscordMarkdown(f.Username), f.UserID, f.SessionID, f.Err))
	}

	allEntrantDetails := make([]string, 0, len(entrants))
	for _, ent := range entrants {
		allEntrantDetails = append(allEntrantDetails, fmt.Sprintf("uid=%s sid=%s user=%s", ent.UserID, ent.SessionID, EscapeDiscordMarkdown(ent.Username)))
	}

	logger.Info("Pre-join ping validation failed",
		zap.String("mid", label.ID.UUID.String()),
		zap.String("group_id", groupID),
		zap.String("endpoint", endpoint.String()),
		zap.Int("party_size", len(entrants)),
		zap.Int("failures", len(failures)),
		zap.Strings("failure_details", failureDetails),
	)

	// Audit log at guild level.
	auditMsg := fmt.Sprintf("Pre-join ping validation failed for match `%s` (endpoint: `%s`):\n**Failed members:** %s\n**All party members:** %s\n**Game server:** %s",
		label.ID.UUID.String(),
		endpoint.ExternalAddress(),
		strings.Join(failureDetails, "; "),
		strings.Join(allEntrantDetails, "; "),
		EscapeDiscordMarkdown(label.GameServer.Username),
	)
	if _, err := p.appBot.LogAuditMessage(ctx, groupID, auditMsg, true); err != nil {
		logger.Warn("Failed to send pre-join ping audit message", zap.Error(err))
	}

	// User error log with full details.
	errorMsg := fmt.Sprintf("```fix\nPre-join ping validation failed\n\nMatch: %s\nEndpoint: %s\nGame Server: %s\n\nFailed members:\n  %s\n\nAll party members:\n  %s\n```",
		label.ID.UUID.String(),
		endpoint.ExternalAddress(),
		EscapeDiscordMarkdown(label.GameServer.Username),
		strings.Join(failureDetails, "\n  "),
		strings.Join(allEntrantDetails, "\n  "),
	)
	if _, err := p.appBot.LogUserErrorMessage(ctx, groupID, errorMsg, false); err != nil {
		logger.Warn("Failed to send pre-join ping error message", zap.Error(err))
	}

	// The first entrant is the session running this find. If every failure is
	// someone else, the player did nothing wrong: say it was their party rather
	// than "internal error". The wrapped sentinel is the same either way, so
	// callers still skip the server.
	initiatorFailed := false
	for _, f := range failures {
		if len(entrants) > 0 && f.SessionID == entrants[0].SessionID {
			initiatorFailed = true
			break
		}
	}
	if !initiatorFailed {
		return fmt.Errorf("%w: %w", ErrPreJoinPingFailed, NewLobbyErrorf(BadRequest, "party member could not reach that server (%d of %d party members failed the ping check)",
			len(failures), len(entrants)))
	}

	return fmt.Errorf("%w: %w", ErrPreJoinPingFailed, NewLobbyErrorf(Timeout, "your connection to that server is too slow or unreachable"))
}

// isPrivateMatch returns true if the mode is a private lobby that should
// have relaxed RTT requirements for pre-join ping validation.
func isPrivateMatch(mode evr.Symbol) bool {
	return mode == evr.ModeArenaPrivate || mode == evr.ModeCombatPrivate || mode == evr.ModeSocialPrivate
}
