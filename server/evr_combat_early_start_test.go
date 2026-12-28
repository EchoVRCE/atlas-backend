package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

const earlyStartGroup = "00000000-0000-4000-8000-0000000c0de1" // the group_id combatSortEntry sets

func earlyStartSettings(t *testing.T, edit func(*GlobalMatchmakingSettings)) {
	t.Helper()
	prev := serviceSettings.Load()
	t.Cleanup(func() { serviceSettings.Store(prev) })
	data := &ServiceSettingsData{}
	FixDefaultServiceSettings(NewRuntimeGoLogger(zap.NewNop()), data)
	data.Matchmaking.EnableCombatEarlyStart = true
	if edit != nil {
		edit(&data.Matchmaking)
	}
	serviceSettings.Store(data)
}

func testPredictor(stored map[string]QueueHabit) *CombatQueuePredictor {
	q := NewCombatQueuePredictor()
	q.load = func(_ context.Context, userID string, now time.Time) (QueueHabit, error) {
		h := stored[userID]
		h.UpdatedAt = now
		return h, nil
	}
	q.watched, q.watchedLoaded = DefaultCombatEarlyStartLearnHours*time.Hour, true
	q.saveWatched = func(context.Context, time.Duration) error { return nil }
	q.save = func(_ context.Context, userID string, h QueueHabit) error {
		stored[userID] = h
		return nil
	}
	return q
}

// onlineFans is n players of the group who queue for combat about once a minute.
func onlineFans(n int, groupID string, stored map[string]QueueHabit) []onlinePlayer {
	var online []onlinePlayer
	for i := range n {
		id := fmt.Sprintf("fan-%s-%d", groupID, i)
		stored[id] = QueueHabit{Queues: 200, IdleMinutes: 200, CombatPicks: 200}
		online = append(online, onlinePlayer{UserID: id, GroupID: groupID})
	}
	return online
}

func runEarlyStart(q *CombatQueuePredictor, entries []*MatchmakerEntry) [][]runtime.MatchmakerEntry {
	m := NewSkillBasedMatchmaker()
	m.queuePredictor = q
	return m.EvrMatchmakerFn(context.Background(), NewRuntimeGoLogger(zap.NewNop()), nil, nil, asRuntime(entries))
}

func matchSizes(matches [][]runtime.MatchmakerEntry) string {
	sizes := []int{}
	for _, m := range matches {
		sizes = append(sizes, len(m))
	}
	return fmt.Sprint(sizes)
}

// combatSortEntry tickets have waited 10 s, with a failsafe of 300 s.
func TestCombatEarlyStart(t *testing.T) {
	nop := NewRuntimeGoLogger(zap.NewNop())
	aged := func(es []*MatchmakerEntry, secs int64) []*MatchmakerEntry {
		es[0].Properties["timestamp"] = float64(time.Now().UTC().Unix() - secs)
		return es
	}
	solos := func(n int) []*MatchmakerEntry { return combatSolos(make([]float64, n)...) }
	arena := func() []*MatchmakerEntry {
		es := solos(4)
		for _, e := range es {
			e.Properties["game_mode"] = evr.ModeArenaPublic.String()
		}
		return es
	}
	mixed := func() []*MatchmakerEntry {
		es := aged(solos(4), 100)
		es[3].Properties["group_id"] = "00000000-0000-4000-8000-0000000c0de2"
		return es
	}

	tests := []struct {
		name       string
		edit       func(*GlobalMatchmakingSettings)
		entries    []*MatchmakerEntry
		fans       int
		fanGroup   string
		noForecast bool
		watched    time.Duration
		want       string
	}{
		{name: "nobody else likely: 2v2 starts", entries: solos(4), want: "[4]"},
		{name: "five queued: four start", entries: solos(5), want: "[4]"},
		{name: "enough likely: wait", entries: solos(4), fans: 10, want: "[]"},
		{name: "enough likely but at the cap: start", entries: aged(solos(4), 50), fans: 10, want: "[4]"},
		{name: "players likely in another guild do not count", entries: solos(4), fans: 10, fanGroup: "other", want: "[4]"},
		{name: "off", edit: func(s *GlobalMatchmakingSettings) { s.EnableCombatEarlyStart = false }, entries: solos(4), want: "[]"},
		{name: "never under 2v2", entries: aged(solos(3), 50), want: "[]"},
		{name: "minimum of six", edit: func(s *GlobalMatchmakingSettings) { s.CombatEarlyStartMinPlayers = 6 }, entries: solos(4), want: "[]"},
		{name: "arena is untouched", entries: arena(), want: "[]"},
		{name: "no forecast: wait", entries: solos(4), noForecast: true, want: "[]"},
		{name: "still learning: wait", entries: solos(4), watched: 71 * time.Hour, want: "[]"},
		{name: "still learning: not at the cap either", entries: aged(solos(4), 50), watched: 71 * time.Hour, want: "[]"},
		{name: "still learning: eight start at once", entries: solos(8), watched: time.Hour, want: "[8]"},
		{name: "guilds are never mixed", entries: mixed(), want: "[]"},
		{name: "eight start at once", entries: solos(8), fans: 10, want: "[8]"},
		{name: "twelve queued: eight start, and the four left", entries: solos(12), want: "[8 4]"},
		{name: "with reservations on", edit: func(s *GlobalMatchmakingSettings) { s.EnableTicketReservation = true }, entries: solos(4), want: "[4]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			earlyStartSettings(t, tt.edit)
			stored := map[string]QueueHabit{}
			q := testPredictor(stored)
			if tt.watched > 0 {
				q.watched = tt.watched
			}
			if !tt.noForecast {
				group := tt.fanGroup
				if group == "" {
					group = earlyStartGroup
				}
				q.Observe(context.Background(), nop, onlineFans(tt.fans, group, stored), time.Now().UTC())
			}
			if got := matchSizes(runEarlyStart(q, tt.entries)); got != tt.want {
				t.Errorf("match sizes = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestCombatQueuePredictor_Forecast(t *testing.T) {
	now := time.Now().UTC()
	nop := NewRuntimeGoLogger(zap.NewNop())
	stored := map[string]QueueHabit{
		"combat": {Queues: 60, IdleMinutes: 120, CombatPicks: 60},
		"arena":  {Queues: 60, IdleMinutes: 120, OtherPicks: 60},
	}
	expect := func(p onlinePlayer) float64 {
		q := testPredictor(stored)
		p.GroupID = "g"
		q.Observe(context.Background(), nop, []onlinePlayer{p}, now)
		e, ok := q.ExpectedCombatJoiners("g", nil, time.Minute, now)
		if !ok {
			t.Fatal("no forecast")
		}
		return e
	}
	combat, arena, unknown := expect(onlinePlayer{UserID: "combat"}), expect(onlinePlayer{UserID: "arena"}), expect(onlinePlayer{UserID: "new"})
	inMatch := expect(onlinePlayer{UserID: "combat", Activity: queueActivityInMatch})
	queued := expect(onlinePlayer{UserID: "combat", Activity: queueActivityQueued})
	if !(combat > unknown && unknown > arena && arena > 0) {
		t.Errorf("want combat > unknown > arena > 0, got %.3f, %.3f, %.3f", combat, unknown, arena)
	}
	if inMatch >= combat/10 || queued != 0 {
		t.Errorf("in a match = %.3f, queued = %.3f; free = %.3f", inMatch, queued, combat)
	}

	q := testPredictor(stored)
	q.Observe(context.Background(), nop, []onlinePlayer{{UserID: "combat", GroupID: "g"}}, now)
	if e, _ := q.ExpectedCombatJoiners("g", map[string]struct{}{"combat": {}}, time.Minute, now); e != 0 {
		t.Errorf("a player already queued is expected again: %.3f", e)
	}
	if _, ok := q.ExpectedCombatJoiners("g", nil, time.Minute, now.Add(2*queueForecastMaxAge)); ok {
		t.Error("an old forecast was used")
	}
}

func TestCombatQueuePredictor_LearnsAndSaves(t *testing.T) {
	now := time.Now().UTC()
	nop := NewRuntimeGoLogger(zap.NewNop())
	stored := map[string]QueueHabit{"u": {CombatPicks: 5}}
	q := testPredictor(stored)

	// A failed load must not end with the stored habit overwritten.
	load := q.load
	q.load = func(context.Context, string, time.Time) (QueueHabit, error) { return QueueHabit{}, errors.New("down") }
	online := []onlinePlayer{{UserID: "u", GroupID: "g"}}
	q.RecordQueue("u", "g", evr.ModeCombatPublic, nil, now)
	q.RecordQueue("u", "g", evr.ModeCombatPublic, nil, now.Add(time.Second)) // the game asking again
	q.RecordQueue("u", "g", evr.ModeSocialPublic, nil, now.Add(time.Second)) // not a match queue
	q.Observe(context.Background(), nop, online, now)
	if stored["u"].CombatPicks != 5 {
		t.Fatalf("saved before the stored habit was loaded: %+v", stored["u"])
	}

	q.load = load
	for i := 1; i <= 6; i++ {
		q.Observe(context.Background(), nop, online, now.Add(time.Duration(i)*queuePredictorInterval))
	}
	// They leave; the next look saves and then forgets them.
	later := now.Add(5 * time.Minute)
	q.Observe(context.Background(), nop, nil, later)
	q.Observe(context.Background(), nop, nil, later.Add(queuePredictorInterval))
	got := stored["u"]
	if got.CombatPicks < 5.9 || got.CombatPicks > 6.01 || got.Queues < 0.9 || got.Queues > 1.01 || got.IdleMinutes < 0.9 || got.IdleMinutes > 1.01 {
		t.Errorf("saved habit = %+v, want about 6 combat picks, 1 queue, 1 idle minute", got)
	}
	if len(q.players) != 0 {
		t.Errorf("%d players still held after leaving", len(q.players))
	}
}

func TestQueueHabitFromResults(t *testing.T) {
	now := time.Now().UTC()
	h := queueHabitFromResults([]PlayerMatchResult{
		{Mode: evr.ModeCombatPublic.String(), CreatedAt: now},
		{Mode: evr.ModeArenaPublic.String(), CreatedAt: now.Add(-queueHabitHalfLife)},
	}, now)
	if h.CombatPicks != 1 || h.OtherPicks != 0.5 || h.Queues != 0 {
		t.Errorf("habit = %+v, want 1 combat pick, 0.5 other, no queues", h)
	}
}

// The learning time adds up over restarts, and does not count the time between.
func TestCombatQueuePredictor_WatchedTime(t *testing.T) {
	nop := NewRuntimeGoLogger(zap.NewNop())
	var stored time.Duration
	down := true
	start := func() *CombatQueuePredictor {
		q := testPredictor(map[string]QueueHabit{})
		q.watched, q.watchedLoaded = 0, false
		q.loadWatched = func(context.Context) (time.Duration, error) {
			if down {
				return 0, errors.New("down")
			}
			return stored, nil
		}
		q.saveWatched = func(_ context.Context, w time.Duration) error { stored = w; return nil }
		return q
	}
	stored = 40 * time.Minute
	now := time.Now().UTC()
	q := start()
	q.Observe(context.Background(), nop, nil, now)
	q.Observe(context.Background(), nop, nil, now.Add(queuePredictorInterval))
	if q.Learned(0) || stored != 40*time.Minute {
		t.Fatalf("stored time not read, but learned = %v, stored = %v", q.Learned(0), stored)
	}
	down = false
	for i := 2; i <= 60; i++ { // 10 minutes in all
		q.Observe(context.Background(), nop, nil, now.Add(time.Duration(i)*queuePredictorInterval))
	}
	q.Stop(context.Background(), nop, now.Add(10*time.Minute))
	if stored != 50*time.Minute {
		t.Fatalf("stored = %v, want 50m", stored)
	}
	q = start()
	later := now.Add(24 * time.Hour)
	q.Observe(context.Background(), nop, nil, later)
	q.Observe(context.Background(), nop, nil, later.Add(queuePredictorInterval))
	if !q.Learned(50*time.Minute+queuePredictorInterval) || q.Learned(51*time.Minute) {
		t.Errorf("watched = %v, want 50m10s", q.watched)
	}
}

// A player who queues when a friend does is expected once the friend queues; a
// player who is only often online with others is not.
func TestCombatQueuePredictor_QueuesWith(t *testing.T) {
	nop := NewRuntimeGoLogger(zap.NewNop())
	ctx := context.Background()
	q := testPredictor(map[string]QueueHabit{})
	now := time.Now().UTC()
	look := func(friendQueued bool) {
		friend := onlinePlayer{UserID: "friend", GroupID: "g"}
		if friendQueued {
			friend.Activity, friend.Combat = queueActivityQueued, true
		}
		q.Observe(ctx, nop, []onlinePlayer{friend, {UserID: "follower", GroupID: "g"}, {UserID: "loner", GroupID: "g"}}, now)
		now = now.Add(queuePredictorInterval)
	}
	for range 10 {
		for range 60 {
			look(false)
		}
		look(true)
		q.RecordQueue("follower", "g", evr.ModeCombatPublic, nil, now)
		for range 5 {
			look(true)
		}
	}
	chance := func(id string) float64 {
		others := map[string]struct{}{"friend": {}, "follower": {}, "loner": {}}
		delete(others, id)
		e, _ := q.ExpectedCombatJoiners("g", others, time.Minute, now)
		return e
	}
	look(false)
	alone, loner := chance("follower"), chance("loner")
	look(true)
	withFriend, lonerWith := chance("follower"), chance("loner")
	if withFriend < 2*alone {
		t.Errorf("follower: %.3f with the friend queued, %.3f without", withFriend, alone)
	}
	if lonerWith > loner*1.05 {
		t.Errorf("loner: %.3f with someone queued, %.3f without", lonerWith, loner)
	}

	// Party members count as together even when nobody was queued yet.
	q.RecordQueue("a", "g2", evr.ModeCombatPublic, []string{"a", "b"}, now)
	if w := q.players["a"].habit.With; w["b"].Together != 1 || len(w) != 1 {
		t.Errorf("party partners = %+v, want b once", w)
	}
}

func TestQueueHabit_PartnersBounded(t *testing.T) {
	h := QueueHabit{}
	h.addPartner("best", QueuePartner{Together: 5})
	for i := range 3 * queueMaxPartners {
		h.addPartner(fmt.Sprint(i), QueuePartner{Together: 1})
	}
	if len(h.With) != queueMaxPartners || h.With["best"].Together != 5 {
		t.Errorf("%d partners kept, best = %+v", len(h.With), h.With["best"])
	}
}
