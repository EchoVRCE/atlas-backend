package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// The game's matchmaker queue API (echovr.exe CR15NetMatchmakerQueue, cr15netmatchmakerqueue.h).
// On every find of seven matchmaker types the game POSTs, on its API connection:
//
//	ready_at_dawn/join_queue?access_token=..&environment=..&queue_id=..           (Join 0x1401788f0)
//	ready_at_dawn/poll_queue_position?access_token=..&environment=..&queue_id=..  (Heartbeat 0x140170990)
//	ready_at_dawn/leave_queue?access_token=..&environment=..&queue_id=..          (Leave 0x1401792b0)
//
// and reads `status` ("queued" -> 1, "accepted" -> 2, "none" -> 0), `queue_position` and
// `estimated_wait_time` (seconds) from the JSON root (UpdateRequestInProgress 0x1401c4290). The matchmaking
// screen's time remaining is estimated_wait_time; with these requests unanswered it stays 0.
//
// Matchmaking itself runs through the lobby find, so the queue here only tracks who is waiting: the routes
// answer "queued" with queue_position (1 + the waiting entries of the same queue that joined earlier) and an
// estimate. The position must be sent: an absent one is stored as -1 and the FIND MATCH bar then shows
// 00:00 even with an estimate (seen 2026-11-17 22:59).
//
// The estimate is the median of recent waits that ended in a match, minus the time already waited
// (defaultQueueEstimate until enough samples exist). A wait ends in a match when Atlas sends the player a
// lobby join for that queue's mode (MatchedAddr, from LobbyJoinEntrants) before the game's leave_queue; a
// leave without one is a cancel and is not sampled. Once a player has waited past the estimate, it is
// re-estimated from the longer waits only (their median minus the wait so far), or, when none were longer,
// a fresh typical wait that keeps counting down: never a 0 or a number that stays. The game asks every queue_heartbeat_interval (1 s;
// setting queue_heartbeat_interval_seconds).
const (
	matchmakerQueuePath       = "/ready_at_dawn/{action:join_queue|poll_queue_position|leave_queue}"
	defaultQueueEstimate      = 60 * time.Second
	queueEstimateSampleWindow = 20
	queueEstimateMinSamples   = 3
	queueEntryTTL             = 30 * time.Minute
	queueMaxEntries           = 10000
	// A completed wait outside this range is not a measurement of a queue (a join/leave pair sent back to
	// back, or an entry that sat until its TTL) and is not sampled.
	queueMinSample = 1 * time.Second
	queueMaxSample = 30 * time.Minute
	// queue_id comes from the request: bounded in length and charset, and only this many distinct ids keep
	// samples (the oldest is dropped), so junk ids cannot grow the estimator.
	queueIDMaxLength = 64
	queueMaxSampled  = 64
)

// validMatchmakerQueueID: 1..queueIDMaxLength of [A-Za-z0-9_.:-].
func validMatchmakerQueueID(id string) bool {
	if id == "" || len(id) > queueIDMaxLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '.', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// queueAddrToken: the entry key of a client that sent no access token (EVR-Runtime's stand-in), by host.
func queueAddrToken(host string) string { return "addr:" + host }

// matchmakerQueueEstimator is the one the HTTP routes use; LobbyJoinEntrants reports matches to it.
var matchmakerQueueEstimator *MatchmakerQueueEstimator

type matchmakerQueueKey struct {
	tokenDigest string
	queueID     string
}

// MatchmakerQueueEstimator holds the joins in flight and the recent completed waits per queue id.
type MatchmakerQueueEstimator struct {
	mu     sync.Mutex
	now    func() time.Time
	joined map[matchmakerQueueKey]time.Time
	// matched: when a joined entry's player was sent a lobby join for that queue's mode.
	matched map[matchmakerQueueKey]time.Time
	samples map[string][]time.Duration
	// sampledOrder lists the queue ids in `samples`, oldest first (first sample).
	sampledOrder []string
}

func NewMatchmakerQueueEstimator(now func() time.Time) *MatchmakerQueueEstimator {
	if now == nil {
		now = time.Now
	}
	return &MatchmakerQueueEstimator{
		now:     now,
		joined:  make(map[matchmakerQueueKey]time.Time),
		matched: make(map[matchmakerQueueKey]time.Time),
		samples: make(map[string][]time.Duration),
	}
}

func matchmakerQueueKeyFor(accessToken, queueID string) matchmakerQueueKey {
	digest := sha256.Sum256([]byte(accessToken))
	return matchmakerQueueKey{tokenDigest: hex.EncodeToString(digest[:]), queueID: queueID}
}

func (e *MatchmakerQueueEstimator) evictLocked(now time.Time) {
	for k, at := range e.joined {
		if now.Sub(at) > queueEntryTTL {
			delete(e.joined, k)
			delete(e.matched, k)
		}
	}
	for len(e.joined) >= queueMaxEntries {
		var oldestKey matchmakerQueueKey
		var oldest time.Time
		first := true
		for k, at := range e.joined {
			if first || at.Before(oldest) {
				oldestKey, oldest, first = k, at, false
			}
		}
		delete(e.joined, oldestKey)
		delete(e.matched, oldestKey)
	}
}

func medianOf(s []time.Duration) time.Duration {
	sorted := append([]time.Duration(nil), s...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[len(sorted)/2]
}

// remainingLocked: the time still expected for an entry that has waited `waited` in queueID.
func (e *MatchmakerQueueEstimator) remainingLocked(queueID string, waited time.Duration) time.Duration {
	s := e.samples[queueID]
	typical := defaultQueueEstimate
	if len(s) >= queueEstimateMinSamples {
		typical = medianOf(s)
	}
	if waited < typical {
		return typical - waited
	}
	// Past the estimate: only the waits that lasted longer say how much is left.
	var longer []time.Duration
	for _, d := range s {
		if d > waited {
			longer = append(longer, d)
		}
	}
	if len(longer) > 0 {
		return medianOf(longer) - waited
	}
	// Longer than every wait seen: count down one more typical wait at a time, from where the last ran out
	// (a constant answer froze the bar at 01:00, 2026-11-17 23:45).
	return typical - (waited-typical)%typical
}

// Join records the first join of (token, queue) and returns the seconds the game should expect to wait and
// the entry's 1-based place among the waiting entries of that queue (by join time).
// A poll for an unknown entry (the server restarted, the entry expired) is a join.
func (e *MatchmakerQueueEstimator) JoinOrPoll(accessToken, queueID string) (int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	key := matchmakerQueueKeyFor(accessToken, queueID)
	at, ok := e.joined[key]
	if !ok {
		e.evictLocked(now)
		e.joined[key] = now
		at = now
	}
	remaining := e.remainingLocked(queueID, now.Sub(at))
	position := 1
	for k, other := range e.joined {
		if k.queueID == queueID && k != key && (other.Before(at) || other.Equal(at) && k.tokenDigest < key.tokenDigest) {
			position++
		}
	}
	return int(remaining / time.Second), position
}

// MatchedAddr marks the waiting entries of the player at host (the queue's "addr:" key) whose queue id is the
// mode of the lobby Atlas has just sent them: their wait ended in a match.
func (e *MatchmakerQueueEstimator) MatchedAddr(host string, mode evr.Symbol) {
	if host == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	digest := matchmakerQueueKeyFor(queueAddrToken(host), "").tokenDigest
	for k := range e.joined {
		if k.tokenDigest == digest && evr.ToSymbol(k.queueID) == mode {
			if _, done := e.matched[k]; !done {
				e.matched[k] = now
			}
		}
	}
}

// markMatched marks one entry (token, queue) as ended in a match, if it is waiting.
func (e *MatchmakerQueueEstimator) markMatched(accessToken, queueID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := matchmakerQueueKeyFor(accessToken, queueID)
	if _, ok := e.joined[key]; ok {
		if _, done := e.matched[key]; !done {
			e.matched[key] = e.now()
		}
	}
}

// Leave ends the wait. A wait that ended in a match (MatchedAddr) is sampled, up to the match; a cancel is not.
func (e *MatchmakerQueueEstimator) Leave(accessToken, queueID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := matchmakerQueueKeyFor(accessToken, queueID)
	at, ok := e.joined[key]
	if !ok {
		return
	}
	matchedAt, matched := e.matched[key]
	delete(e.joined, key)
	delete(e.matched, key)
	if !matched {
		return
	}
	wait := matchedAt.Sub(at)
	if wait < queueMinSample || wait > queueMaxSample {
		return
	}
	existing, known := e.samples[queueID]
	if !known {
		for len(e.sampledOrder) >= queueMaxSampled {
			delete(e.samples, e.sampledOrder[0])
			e.sampledOrder = e.sampledOrder[1:]
		}
		e.sampledOrder = append(e.sampledOrder, queueID)
	}
	s := append(existing, wait)
	if len(s) > queueEstimateSampleWindow {
		s = s[len(s)-queueEstimateSampleWindow:]
	}
	e.samples[queueID] = s
}

type matchmakerQueueResponse struct {
	Status            string `json:"status"`
	QueuePosition     *int   `json:"queue_position,omitempty"`
	EstimatedWaitTime *int   `json:"estimated_wait_time,omitempty"`
}

// NewMatchmakerQueueHandler answers the game's three queue requests; the action is the {action} path variable
// of matchmakerQueuePath.
func NewMatchmakerQueueHandler(logger runtime.Logger, estimator *MatchmakerQueueEstimator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &routeRecorder{ResponseWriter: w}
		q := r.URL.Query()
		accessToken, queueID := q.Get("access_token"), q.Get("queue_id")
		fields := map[string]interface{}{
			"action":   mux.Vars(r)["action"],
			"queue_id": queueID,
			"token":    routeTokenLabel(accessToken),
		}
		// One record per request, whatever path returns.
		defer func() { recordRoute(logger, "matchmaker queue request", r, rec, start, fields) }()

		if r.Method != http.MethodPost && r.Method != http.MethodGet {
			rec.Header().Set("Allow", "GET, POST")
			http.Error(rec, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !validMatchmakerQueueID(queueID) {
			http.Error(rec, "a valid queue_id is required", http.StatusBadRequest)
			return
		}
		if accessToken == "" {
			// Clients without the Oculus platform (EVR-Runtime's queue token stand-in) send an empty token: tell
			// their queue entries apart by the connection's host instead. Only the estimate depends on this key.
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			accessToken = queueAddrToken(host)
			fields["token"] = "addr"
		}
		var resp matchmakerQueueResponse
		switch mux.Vars(r)["action"] {
		case "join_queue", "poll_queue_position":
			wait, position := estimator.JoinOrPoll(accessToken, queueID)
			resp = matchmakerQueueResponse{Status: "queued", QueuePosition: &position, EstimatedWaitTime: &wait}
			fields["estimated_wait_time"] = wait
			fields["queue_position"] = position
		case "leave_queue":
			estimator.Leave(accessToken, queueID)
			resp = matchmakerQueueResponse{Status: "none"}
		default:
			http.NotFound(rec, r)
			return
		}
		rec.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rec).Encode(resp)
	}
}

// RegisterMatchmakerQueueHTTP registers the three queue routes on the runtime's HTTP router.
func RegisterMatchmakerQueueHTTP(logger runtime.Logger, initializer runtime.Initializer, estimator *MatchmakerQueueEstimator) error {
	matchmakerQueueEstimator = estimator
	return initializer.RegisterHttp(matchmakerQueuePath, NewMatchmakerQueueHandler(logger, estimator), http.MethodPost, http.MethodGet)
}
