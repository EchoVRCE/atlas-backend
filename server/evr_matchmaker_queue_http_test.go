package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

type queueClock struct{ now time.Time }

func (c *queueClock) Now() time.Time { return c.now }

func newQueueRouter(est *MatchmakerQueueEstimator) *mux.Router {
	r := mux.NewRouter()
	r.HandleFunc(matchmakerQueuePath, NewMatchmakerQueueHandler(NewRuntimeGoLogger(zap.NewNop()), est)).Methods(http.MethodPost, http.MethodGet)
	return r
}

type queueReply struct {
	Status            string `json:"status"`
	QueuePosition     *int   `json:"queue_position"`
	EstimatedWaitTime *int   `json:"estimated_wait_time"`
}

func queueDo(t *testing.T, r *mux.Router, method, action, token, queue string) (int, queueReply) {
	t.Helper()
	url := "/ready_at_dawn/" + action + "?access_token=" + token + "&environment=live&queue_id=" + queue
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(method, url, nil))
	var reply queueReply
	if rr.Code == http.StatusOK {
		if got := rr.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("content type = %q", got)
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &reply); err != nil {
			t.Fatalf("body %q: %v", rr.Body.String(), err)
		}
	}
	return rr.Code, reply
}

// queueMatchLeave: the player's wait ends in a match after `wait`, then the game leaves the queue.
func queueMatchLeave(t *testing.T, r *mux.Router, est *MatchmakerQueueEstimator, clock *queueClock, token, queue string,
	wait time.Duration) {
	t.Helper()
	clock.now = clock.now.Add(wait)
	est.markMatched(token, queue)
	clock.now = clock.now.Add(2 * time.Second) // the leave comes a little after the lobby join
	if code, reply := queueDo(t, r, http.MethodPost, "leave_queue", token, queue); code != http.StatusOK ||
		reply.Status != "none" || reply.EstimatedWaitTime != nil {
		t.Fatalf("leave = %d %+v", code, reply)
	}
}

func TestMatchmakerQueueJoinAnswersQueuedWithTheFallbackEstimate(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	r := newQueueRouter(NewMatchmakerQueueEstimator(clock.Now))
	code, reply := queueDo(t, r, http.MethodPost, "join_queue", "tok", "arena")
	if code != http.StatusOK || reply.Status != "queued" {
		t.Fatalf("join = %d %+v", code, reply)
	}
	if reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != int(defaultQueueEstimate/time.Second) {
		t.Errorf("estimate = %v, want %d", reply.EstimatedWaitTime, int(defaultQueueEstimate/time.Second))
	}
	if reply.QueuePosition == nil || *reply.QueuePosition != 1 {
		t.Errorf("queue_position = %v, want 1 (absent reads as -1 and the bar shows 00:00)", reply.QueuePosition)
	}
}

func TestMatchmakerQueuePollCountsDownThenReEstimatesInsteadOfStayingAtZero(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	r := newQueueRouter(NewMatchmakerQueueEstimator(clock.Now))
	queueDo(t, r, http.MethodPost, "join_queue", "tok", "arena")
	clock.now = clock.now.Add(20 * time.Second)
	_, reply := queueDo(t, r, http.MethodPost, "poll_queue_position", "tok", "arena")
	if reply.Status != "queued" || reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != 40 {
		t.Fatalf("poll after 20 s = %+v, want queued, 40", reply)
	}
	clock.now = clock.now.Add(100 * time.Second) // waited 120 s: two typical waits
	_, reply = queueDo(t, r, http.MethodPost, "poll_queue_position", "tok", "arena")
	if reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != int(defaultQueueEstimate/time.Second) {
		t.Fatalf("poll after the estimate ran out = %+v, want one more typical wait (%d)", reply,
			int(defaultQueueEstimate/time.Second))
	}
	// ...and that wait counts down too (it froze at 01:00 before, 2026-11-17 23:45).
	clock.now = clock.now.Add(15 * time.Second)
	_, reply = queueDo(t, r, http.MethodPost, "poll_queue_position", "tok", "arena")
	if want := int(defaultQueueEstimate/time.Second) - 15; reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != want {
		t.Fatalf("poll 15 s later = %+v, want %d", reply, want)
	}
}

func TestMatchmakerQueueEstimateIsTheMedianOfCompletedWaitsPerQueue(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	r := newQueueRouter(est)
	for i, wait := range []time.Duration{10 * time.Second, 30 * time.Second, 50 * time.Second} {
		tok := "t" + string(rune('a'+i))
		queueDo(t, r, http.MethodPost, "join_queue", tok, "arena")
		queueMatchLeave(t, r, est, clock, tok, "arena", wait)
	}
	// Another queue's long waits must not leak into this one.
	for i := 0; i < 3; i++ {
		tok := "c" + string(rune('a'+i))
		queueDo(t, r, http.MethodPost, "join_queue", tok, "combat")
		queueMatchLeave(t, r, est, clock, tok, "combat", 900*time.Second)
	}
	_, reply := queueDo(t, r, http.MethodPost, "join_queue", "fresh", "arena")
	if reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != 30 {
		t.Errorf("estimate after samples 10/30/50 = %v, want the median 30", reply.EstimatedWaitTime)
	}
	// A queue with no samples gets the fallback.
	_, other := queueDo(t, r, http.MethodPost, "join_queue", "fresh", "news")
	if other.EstimatedWaitTime == nil || *other.EstimatedWaitTime != int(defaultQueueEstimate/time.Second) {
		t.Errorf("unsampled queue estimate = %v, want the fallback", other.EstimatedWaitTime)
	}
}

func TestMatchmakerQueueEntriesAreKeyedPerTokenAndNeverLogTheToken(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	r := newQueueRouter(est)
	queueDo(t, r, http.MethodPost, "join_queue", "alice", "arena")
	clock.now = clock.now.Add(25 * time.Second)
	_, bob := queueDo(t, r, http.MethodPost, "join_queue", "bob", "arena")
	if bob.EstimatedWaitTime == nil || *bob.EstimatedWaitTime != 60 {
		t.Errorf("bob's wait started at his own join, got %v", bob.EstimatedWaitTime)
	}
	if bob.QueuePosition == nil || *bob.QueuePosition != 2 {
		t.Errorf("bob joined after alice: position %v, want 2", bob.QueuePosition)
	}
	_, alice := queueDo(t, r, http.MethodPost, "poll_queue_position", "alice", "arena")
	if alice.QueuePosition == nil || *alice.QueuePosition != 1 {
		t.Errorf("alice joined first: position %v, want 1", alice.QueuePosition)
	}
	est.mu.Lock()
	defer est.mu.Unlock()
	for k := range est.joined {
		if strings.Contains(k.tokenDigest, "alice") || strings.Contains(k.tokenDigest, "bob") {
			t.Errorf("a token is held in the clear: %q", k.tokenDigest)
		}
	}
}

func TestMatchmakerQueueRejectsMissingParametersAndOtherActions(t *testing.T) {
	r := newQueueRouter(NewMatchmakerQueueEstimator(nil))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/ready_at_dawn/join_queue?environment=live", nil))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("missing parameters = %d, want 400", rr.Code)
	}
	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/ready_at_dawn/accept_queue?access_token=a&queue_id=b", nil))
	if rr.Code != http.StatusNotFound {
		t.Errorf("unknown action = %d, want 404", rr.Code)
	}
	rr = httptest.NewRecorder()
	NewMatchmakerQueueHandler(NewRuntimeGoLogger(zap.NewNop()), NewMatchmakerQueueEstimator(nil)).ServeHTTP(rr,
		httptest.NewRequest(http.MethodDelete, "/ready_at_dawn/join_queue?access_token=a&queue_id=b", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d, want 405", rr.Code)
	}
}

// The game's Find / LoginSettingsChanged take their normal branch while queue.state != 2 (queued and none
// both do); an "accepted" answer is the only one that would change matchmaking (echovr.exe 0x140168500,
// 0x140180550). This server has no queue to accept anyone from, so no request, in any state, may say it.
func TestMatchmakerQueueNeverAnswersAccepted(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	r := newQueueRouter(NewMatchmakerQueueEstimator(clock.Now))
	allowed := map[string]bool{"queued": true, "none": true}
	check := func(label, action, token, queue string) {
		t.Helper()
		code, reply := queueDo(t, r, http.MethodPost, action, token, queue)
		if code != http.StatusOK {
			t.Fatalf("%s: %s = %d", label, action, code)
		}
		if !allowed[reply.Status] {
			t.Errorf("%s: %s answered status %q", label, action, reply.Status)
		}
	}
	for _, action := range []string{"join_queue", "poll_queue_position", "leave_queue"} {
		check("fresh", action, "never-joined", "arena")
	}
	check("join", "join_queue", "tok", "arena")
	for _, elapsed := range []time.Duration{time.Second, defaultQueueEstimate, 10 * defaultQueueEstimate} {
		clock.now = clock.now.Add(elapsed)
		check("poll after "+elapsed.String(), "poll_queue_position", "tok", "arena")
	}
	check("leave", "leave_queue", "tok", "arena")
	check("after samples", "join_queue", "tok", "arena")
	check("after samples", "poll_queue_position", "tok", "arena")
}

func TestMatchmakerQueueRejectsMalformedQueueIDs(t *testing.T) {
	r := newQueueRouter(NewMatchmakerQueueEstimator(nil))
	long := strings.Repeat("a", queueIDMaxLength+1)
	for _, id := range []string{long, "has space", "a/b", "a%00b", "ünï", "a;b", "<x>"} {
		rr := httptest.NewRecorder()
		url := "/ready_at_dawn/join_queue?access_token=t&queue_id=" + strings.ReplaceAll(id, " ", "%20")
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, url, nil))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("queue_id %q = %d, want 400", id, rr.Code)
		}
	}
	for _, id := range []string{"a", strings.Repeat("a", queueIDMaxLength), "arena_2.0:eu-west"} {
		if code, _ := queueDo(t, r, http.MethodPost, "join_queue", "t", id); code != http.StatusOK {
			t.Errorf("queue_id %q = %d, want 200", id, code)
		}
	}
}

func TestMatchmakerQueueOnlyKeepsSamplesForABoundedNumberOfQueues(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	r := newQueueRouter(est)
	total := queueMaxSampled + 40
	for i := 0; i < total; i++ {
		id := "q" + strconv.Itoa(i)
		queueDo(t, r, http.MethodPost, "join_queue", "t", id)
		queueMatchLeave(t, r, est, clock, "t", id, 5*time.Second)
	}
	est.mu.Lock()
	defer est.mu.Unlock()
	if len(est.samples) != queueMaxSampled || len(est.sampledOrder) != queueMaxSampled {
		t.Fatalf("sampled queues = %d (order %d), want %d", len(est.samples), len(est.sampledOrder), queueMaxSampled)
	}
	if _, ok := est.samples["q0"]; ok {
		t.Error("the oldest queue id was not evicted")
	}
	if _, ok := est.samples["q"+strconv.Itoa(total-1)]; !ok {
		t.Error("the newest queue id was evicted")
	}
}

func TestMatchmakerQueueIgnoresWaitsOutsideTheSaneRange(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	r := newQueueRouter(est)
	for i, wait := range []time.Duration{0, 500 * time.Millisecond, queueMaxSample + time.Second, 24 * time.Hour} {
		tok := "t" + strconv.Itoa(i)
		queueDo(t, r, http.MethodPost, "join_queue", tok, "arena")
		clock.now = clock.now.Add(wait)
		est.markMatched(tok, "arena")
		queueDo(t, r, http.MethodPost, "leave_queue", tok, "arena")
	}
	est.mu.Lock()
	n := len(est.samples["arena"])
	est.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d samples kept from out-of-range waits, want 0", n)
	}
	// The bounds themselves are kept.
	for i, wait := range []time.Duration{queueMinSample, queueMaxSample} {
		tok := "b" + strconv.Itoa(i)
		queueDo(t, r, http.MethodPost, "join_queue", tok, "arena")
		clock.now = clock.now.Add(wait)
		est.markMatched(tok, "arena")
		queueDo(t, r, http.MethodPost, "leave_queue", tok, "arena")
	}
	est.mu.Lock()
	defer est.mu.Unlock()
	if len(est.samples["arena"]) != 2 {
		t.Errorf("samples = %d, want the two boundary waits", len(est.samples["arena"]))
	}
}

// Clients without the Oculus platform send an empty access_token (EVR-Runtime's queue token stand-in): answered,
// keyed by the connection's host.
func TestMatchmakerQueueAcceptsEmptyToken(t *testing.T) {
	r := newQueueRouter(NewMatchmakerQueueEstimator(nil))
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/ready_at_dawn/join_queue?access_token=&environment=live&queue_id=social_2.0", nil)
	req.RemoteAddr = "192.168.1.157:50000"
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("empty token = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	var reply struct {
		Status            string `json:"status"`
		EstimatedWaitTime *int   `json:"estimated_wait_time"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &reply); err != nil || reply.Status != "queued" || reply.EstimatedWaitTime == nil {
		t.Fatalf("reply = %+v (%v), want queued with an estimate", reply, err)
	}
}

// A leave without a match is a cancel: it teaches the estimate nothing (testers cancelling after a few seconds
// made it read 12 s, 2026-11-17 23:35).
func TestMatchmakerQueueCancelsAreNotSampled(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	r := newQueueRouter(est)
	for i := 0; i < 5; i++ {
		tok := "x" + strconv.Itoa(i)
		queueDo(t, r, http.MethodPost, "join_queue", tok, "arena")
		clock.now = clock.now.Add(6 * time.Second)
		queueDo(t, r, http.MethodPost, "leave_queue", tok, "arena")
	}
	_, reply := queueDo(t, r, http.MethodPost, "join_queue", "fresh", "arena")
	if reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != int(defaultQueueEstimate/time.Second) {
		t.Errorf("estimate after five cancels = %v, want the fallback", reply.EstimatedWaitTime)
	}
}

// Past the typical wait, the estimate comes from the waits that lasted longer.
func TestMatchmakerQueueReEstimatesFromLongerWaits(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	r := newQueueRouter(est)
	for i, wait := range []time.Duration{20 * time.Second, 30 * time.Second, 40 * time.Second, 100 * time.Second, 120 * time.Second} {
		tok := "s" + strconv.Itoa(i)
		queueDo(t, r, http.MethodPost, "join_queue", tok, "arena")
		queueMatchLeave(t, r, est, clock, tok, "arena", wait)
	}
	queueDo(t, r, http.MethodPost, "join_queue", "me", "arena")
	clock.now = clock.now.Add(50 * time.Second) // past the median 40: the longer waits are 100 and 120
	_, reply := queueDo(t, r, http.MethodPost, "poll_queue_position", "me", "arena")
	if reply.EstimatedWaitTime == nil || *reply.EstimatedWaitTime != 70 {
		t.Errorf("estimate after 50 s = %v, want 120-50 = 70 (median of the longer waits minus the wait)", reply.EstimatedWaitTime)
	}
}

// A lobby join sent to the player's address for the queue's mode marks that queue's wait as matched.
func TestMatchmakerQueueMatchedAddrMarksOnlyThatModesQueue(t *testing.T) {
	clock := &queueClock{now: time.Unix(1_000_000, 0)}
	est := NewMatchmakerQueueEstimator(clock.Now)
	host := "192.0.2.7"
	tok := queueAddrToken(host)
	est.JoinOrPoll(tok, "echo_arena")
	est.JoinOrPoll(tok, "social_2.0")
	est.JoinOrPoll(queueAddrToken("192.0.2.8"), "echo_arena")
	clock.now = clock.now.Add(25 * time.Second)
	est.MatchedAddr(host, evr.ModeArenaPublic)
	est.mu.Lock()
	n := len(est.matched)
	_, arena := est.matched[matchmakerQueueKeyFor(tok, "echo_arena")]
	est.mu.Unlock()
	if n != 1 || !arena {
		t.Fatalf("matched = %d entries (arena %v), want only this player's echo_arena", n, arena)
	}
	est.Leave(tok, "echo_arena")
	est.mu.Lock()
	defer est.mu.Unlock()
	if s := est.samples["echo_arena"]; len(s) != 1 || s[0] != 25*time.Second {
		t.Errorf("echo_arena samples = %v, want [25s]", s)
	}
}
