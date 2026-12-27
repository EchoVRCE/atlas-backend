package server

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Combat queue prediction.
//
// While enable_combat_early_start is on, atlas watches who is online and learns
// how often each player queues, how often that is for combat, and whose queueing
// brings them in. For the first combat_early_start_learn_hours (72) it only
// watches and logs. After that the matchmaker uses it to estimate how many more
// players will join a guild's combat queue soon, and starts a small combat match
// instead of holding out for eight when nobody else is likely to come
// (evr_matchmaker_early_start.go).
//
// Skill, wins and score are not inputs: combat is never skill-gated at match
// creation (issue #479). They only sort the teams of a match already made.

const (
	queuePredictorInterval = 10 * time.Second
	// queueForecastMaxAge is how old a forecast may be and still be used.
	queueForecastMaxAge = 3 * queuePredictorInterval
	queueHabitSaveEvery = 10 * time.Minute
	// The game sends its find again while it is already queued; the same mode
	// within this window is the same choice.
	queueChoiceRepeatWindow = 2 * time.Minute
	queueHabitHalfLife      = 14 * 24 * time.Hour
	queueHabitSeedMatches   = 200

	// What a player with no history is assumed to do: 3 queues in 30 minutes of
	// being free to queue, half of them for combat.
	queuePriorQueues      = 3.0
	queuePriorIdleMinutes = 30.0
	queuePriorPicks       = 1.0

	// queueInMatchFactor scales the rate of a player who is in a match now: they
	// may leave it to queue, but rarely do.
	queueInMatchFactor = 0.05

	// queuePartnerPriorMinutes is how much watching it takes for a partner's
	// effect to count half: until then the player's own rate stands in.
	queuePartnerPriorMinutes = 10.0
	queueMaxPartners         = 32
	queueReportEvery         = time.Hour
	queueReportPlayers       = 10

	queueHabitStorageKey   = "queueHabit"
	queueWatchedStorageKey = "queueWatched"
)

// QueuePartner is how a player acts while another one is queued for combat.
type QueuePartner struct {
	Together    float64 `json:"together"`     // times they queued for combat with the partner queued or in their party
	IdleMinutes float64 `json:"idle_minutes"` // minutes they were free and did not, while the partner was queued
}

// QueueHabit is what a player has been seen to do, older observations counting
// for less (queueHabitHalfLife).
type QueueHabit struct {
	Queues      float64   `json:"queues"`       // times they queued while watched
	IdleMinutes float64   `json:"idle_minutes"` // minutes online, free to queue, and not queued
	CombatPicks float64   `json:"combat_picks"` // public combat queues, and finished matches from before they were watched
	OtherPicks  float64   `json:"other_picks"`  // the same for public arena
	UpdatedAt   time.Time `json:"updated_at"`

	With map[string]QueuePartner `json:"with,omitempty"` // by the partner's user id

	meta StorableMetadata
}

// QueueWatched is how long the predictor has been watching, over all restarts.
type QueueWatched struct {
	Seconds float64 `json:"seconds"`

	meta StorableMetadata
}

func (QueueWatched) StorageMeta() StorableMetadata {
	return StorableMetadata{Collection: MatchmakerStorageCollection, Key: queueWatchedStorageKey}
}

func (w *QueueWatched) SetStorageMeta(meta StorableMetadata) { w.meta = meta }

func (QueueHabit) StorageMeta() StorableMetadata {
	return StorableMetadata{Collection: MatchmakerStorageCollection, Key: queueHabitStorageKey}
}

func (h *QueueHabit) SetStorageMeta(meta StorableMetadata) { h.meta = meta }

func queueHabitDecay(age time.Duration) float64 {
	if age <= 0 {
		return 1
	}
	return math.Exp2(-float64(age) / float64(queueHabitHalfLife))
}

func (h *QueueHabit) decayTo(now time.Time) {
	if !h.UpdatedAt.IsZero() {
		f := queueHabitDecay(now.Sub(h.UpdatedAt))
		h.Queues *= f
		h.IdleMinutes *= f
		h.CombatPicks *= f
		h.OtherPicks *= f
		for id, p := range h.With {
			h.With[id] = QueuePartner{Together: p.Together * f, IdleMinutes: p.IdleMinutes * f}
		}
	}
	h.UpdatedAt = now
}

func (h *QueueHabit) add(o QueueHabit) {
	h.Queues += o.Queues
	h.IdleMinutes += o.IdleMinutes
	h.CombatPicks += o.CombatPicks
	h.OtherPicks += o.OtherPicks
	for id, p := range o.With {
		h.addPartner(id, p)
	}
}

func (h *QueueHabit) addPartner(userID string, o QueuePartner) {
	if h.With == nil {
		h.With = make(map[string]QueuePartner)
	}
	p := h.With[userID]
	p.Together += o.Together
	p.IdleMinutes += o.IdleMinutes
	h.With[userID] = p
	// Full: forget whoever they queue with least.
	for len(h.With) > queueMaxPartners {
		least := ""
		for id, p := range h.With {
			if id == userID {
				continue
			}
			if l := h.With[least]; least == "" || p.Together < l.Together || (p.Together == l.Together && p.IdleMinutes < l.IdleMinutes) {
				least = id
			}
		}
		delete(h.With, least)
	}
}

// combatRate is how many times per minute the player is expected to queue for
// combat while free to: how often they queue at all, times combat's share of it.
func (h QueueHabit) combatRate() float64 {
	queues := (h.Queues + queuePriorQueues) / (h.IdleMinutes + queuePriorIdleMinutes)
	share := (h.CombatPicks + queuePriorPicks) / (h.CombatPicks + h.OtherPicks + 2*queuePriorPicks)
	return queues * share
}

// partnerRate is combatRate while the partner is queued for combat.
func (h QueueHabit) partnerRate(userID string) float64 {
	p := h.With[userID]
	return (p.Together + h.combatRate()*queuePartnerPriorMinutes) / (p.IdleMinutes + queuePartnerPriorMinutes)
}

// combatRateWith is combatRate given who is queued for combat now: that of the
// partner who brings them in the most, if any does.
func (h QueueHabit) combatRateWith(queued map[string]struct{}) float64 {
	rate := h.combatRate()
	for id := range queued {
		rate = max(rate, h.partnerRate(id))
	}
	return rate
}

type queueActivity int

const (
	queueActivityFree    queueActivity = iota // in the menu or a social lobby
	queueActivityInMatch                      // in any other match
	queueActivityQueued                       // already queued, for any mode
)

// onlinePlayer is one player online now, and the guild they would queue in.
type onlinePlayer struct {
	UserID   string
	GroupID  string
	Activity queueActivity
	Combat   bool // queued, and for combat
}

type queueWatch struct {
	habit      QueueHabit
	loaded     bool // the stored habit is merged in; never save before it is
	dirty      bool
	lastSeen   time.Time
	wasFree    bool
	lastChoice time.Time
	lastMode   evr.Symbol
}

type queueForecastPlayer struct {
	userID string
	rate   float64 // expected combat queues per minute
}

// CombatQueuePredictor watches the online players and forecasts combat queues.
type CombatQueuePredictor struct {
	mu         sync.Mutex
	players    map[string]*queueWatch
	forecast   map[string][]queueForecastPlayer // group id -> its online players
	forecastAt time.Time
	savedAt    time.Time
	reportedAt time.Time
	queued     map[string]map[string]struct{} // group id -> its players queued for combat

	watched       time.Duration // time spent watching, over all restarts
	watchedLoaded bool
	watchedDirty  bool
	watchedAt     time.Time // the last look

	loadWatched func(ctx context.Context) (time.Duration, error)
	saveWatched func(ctx context.Context, watched time.Duration) error
	load        func(ctx context.Context, userID string, now time.Time) (QueueHabit, error)
	save        func(ctx context.Context, userID string, habit QueueHabit) error
}

func NewCombatQueuePredictor() *CombatQueuePredictor {
	return &CombatQueuePredictor{players: make(map[string]*queueWatch)}
}

// Learned is whether at least d has been spent watching. False until the stored
// time has been read.
func (q *CombatQueuePredictor) Learned(d time.Duration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.watchedLoaded && q.watched >= d
}

// RecordQueue notes that a player chose to queue for mode in a guild, with the
// other members of their party, if any.
func (q *CombatQueuePredictor) RecordQueue(userID, groupID string, mode evr.Symbol, party []string, now time.Time) {
	switch mode {
	case evr.ModeCombatPublic, evr.ModeArenaPublic, evr.ModeArenaPublicAI:
	default:
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	w := q.players[userID]
	if w == nil {
		w = &queueWatch{}
		q.players[userID] = w
	}
	repeat := w.lastMode == mode && now.Sub(w.lastChoice) < queueChoiceRepeatWindow
	w.lastMode, w.lastChoice, w.lastSeen = mode, now, now
	if repeat {
		return
	}
	w.habit.decayTo(now)
	w.habit.Queues++
	if mode == evr.ModeCombatPublic {
		w.habit.CombatPicks++
		with := make(map[string]struct{})
		for _, id := range party {
			with[id] = struct{}{}
		}
		for id := range q.queued[groupID] {
			with[id] = struct{}{}
		}
		delete(with, userID)
		for id := range with {
			w.habit.addPartner(id, QueuePartner{Together: 1})
		}
		// The next look replaces this; until then others may follow them in.
		if q.queued == nil {
			q.queued = make(map[string]map[string]struct{})
		}
		if q.queued[groupID] == nil {
			q.queued[groupID] = make(map[string]struct{})
		}
		q.queued[groupID][userID] = struct{}{}
	} else {
		w.habit.OtherPicks++
	}
	w.dirty = true
}

// ExpectedCombatJoiners is how many of the guild's online players, other than
// those in exclude, are expected to queue for combat within horizon. ok is false
// when there is no recent forecast.
func (q *CombatQueuePredictor) ExpectedCombatJoiners(groupID string, exclude map[string]struct{}, horizon time.Duration, now time.Time) (expected float64, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.forecastAt.IsZero() || now.Sub(q.forecastAt) > queueForecastMaxAge {
		return 0, false
	}
	for _, p := range q.forecast[groupID] {
		if _, skip := exclude[p.userID]; skip {
			continue
		}
		expected += 1 - math.Exp(-p.rate*horizon.Minutes())
	}
	return expected, true
}

// Observe takes in who is online now and rebuilds the forecast. It reads and
// writes storage, never while holding the lock the matchmaker needs.
func (q *CombatQueuePredictor) Observe(ctx context.Context, logger runtime.Logger, online []onlinePlayer, now time.Time) {
	q.watch(ctx, logger, now)

	queued := make(map[string]map[string]struct{})
	for _, p := range online {
		if p.Activity == queueActivityQueued && p.Combat {
			if queued[p.GroupID] == nil {
				queued[p.GroupID] = make(map[string]struct{})
			}
			queued[p.GroupID][p.UserID] = struct{}{}
		}
	}

	var toLoad []string
	q.mu.Lock()
	q.queued = queued
	for _, p := range online {
		w := q.players[p.UserID]
		if w == nil {
			w = &queueWatch{}
			q.players[p.UserID] = w
		}
		free := p.Activity == queueActivityFree
		// Only time between two consecutive looks counts as idle.
		if gap := now.Sub(w.lastSeen); free && w.wasFree && gap > 0 && gap <= queueForecastMaxAge {
			w.habit.decayTo(now)
			w.habit.IdleMinutes += gap.Minutes()
			for id := range queued[p.GroupID] {
				w.habit.addPartner(id, QueuePartner{IdleMinutes: gap.Minutes()})
			}
			w.dirty = true
		}
		w.wasFree, w.lastSeen = free, now
		if !w.loaded {
			toLoad = append(toLoad, p.UserID)
		}
	}
	q.mu.Unlock()

	failed := 0
	for _, userID := range toLoad {
		if ctx.Err() != nil {
			return
		}
		habit, err := q.load(ctx, userID, now)
		if err != nil {
			failed++ // tried again at the next look
			continue
		}
		habit.decayTo(now)
		q.mu.Lock()
		if w := q.players[userID]; w != nil && !w.loaded {
			w.habit.decayTo(now)
			w.habit.add(habit)
			w.loaded = true
		}
		q.mu.Unlock()
	}
	if failed > 0 {
		logger.WithField("players", failed).Warn("Failed to load queue habits")
	}

	q.mu.Lock()
	forecast := make(map[string][]queueForecastPlayer)
	for _, p := range online {
		if p.Activity == queueActivityQueued || p.GroupID == "" {
			continue
		}
		rate := q.players[p.UserID].habit.combatRateWith(queued[p.GroupID])
		if p.Activity == queueActivityInMatch {
			rate *= queueInMatchFactor
		}
		forecast[p.GroupID] = append(forecast[p.GroupID], queueForecastPlayer{userID: p.UserID, rate: rate})
	}
	q.forecast, q.forecastAt = forecast, now
	if now.Sub(q.reportedAt) >= queueReportEvery {
		q.reportedAt = now
		q.reportLocked(logger)
	}
	saveAll := now.Sub(q.savedAt) >= queueHabitSaveEvery
	if saveAll {
		q.savedAt = now
	}
	q.mu.Unlock()

	q.flush(ctx, logger, now, saveAll)
}

// watch adds the time since the last look to the time spent watching. A gap, such
// as a restart or the switch being off, is not counted.
func (q *CombatQueuePredictor) watch(ctx context.Context, logger runtime.Logger, now time.Time) {
	q.mu.Lock()
	if gap := now.Sub(q.watchedAt); gap > 0 && gap <= queueForecastMaxAge {
		q.watched += gap
		q.watchedDirty = true
	}
	q.watchedAt = now
	loaded := q.watchedLoaded
	q.mu.Unlock()
	if loaded {
		return
	}
	stored, err := q.loadWatched(ctx)
	if err != nil {
		logger.WithField("error", err.Error()).Warn("Failed to load how long queues have been watched")
		return // tried again at the next look
	}
	q.mu.Lock()
	q.watched += stored
	q.watchedLoaded = true
	q.mu.Unlock()
}

// reportLocked logs, per guild, the online players most likely to queue for
// combat now, and who each of them most often queues with.
func (q *CombatQueuePredictor) reportLocked(logger runtime.Logger) {
	for groupID, players := range q.forecast {
		players = slices.Clone(players)
		slices.SortFunc(players, func(a, b queueForecastPlayer) int { return cmp.Compare(b.rate, a.rate) })
		top := make([]map[string]any, 0, queueReportPlayers)
		for _, p := range players[:min(len(players), queueReportPlayers)] {
			h := q.players[p.userID].habit
			partner := ""
			for id, w := range h.With {
				if w.Together > h.With[partner].Together {
					partner = id
				}
			}
			top = append(top, map[string]any{
				"user_id":          p.userID,
				"combat_queues":    h.CombatPicks,
				"arena_queues":     h.OtherPicks,
				"chance_next_min":  1 - math.Exp(-p.rate),
				"queues_most_with": partner,
			})
		}
		logger.WithFields(map[string]any{
			"group_id":      groupID,
			"online":        len(players),
			"watched_hours": q.watched.Hours(),
			"most_likely":   top,
		}).Info("Combat queue habits")
	}
}

// Stop drops the forecast and saves what was learned; for when the switch is off.
func (q *CombatQueuePredictor) Stop(ctx context.Context, logger runtime.Logger, now time.Time) {
	q.mu.Lock()
	q.forecast, q.forecastAt, q.queued = nil, time.Time{}, nil
	q.mu.Unlock()
	q.flush(ctx, logger, now.Add(2*queueChoiceRepeatWindow), true)
}

// flush saves the players who left, or everybody, and forgets those who left.
func (q *CombatQueuePredictor) flush(ctx context.Context, logger runtime.Logger, now time.Time, all bool) {
	toSave := make(map[string]QueueHabit)
	q.mu.Lock()
	for userID, w := range q.players {
		gone := now.Sub(w.lastSeen) > queueChoiceRepeatWindow
		switch {
		case w.dirty && w.loaded && (gone || all):
			habit := w.habit
			habit.With = maps.Clone(habit.With) // marshalled outside the lock
			toSave[userID] = habit
			w.dirty = false
		case gone:
			delete(q.players, userID)
		}
	}
	watched, saveWatched := q.watched, all && q.watchedLoaded && q.watchedDirty
	if saveWatched {
		q.watchedDirty = false
	}
	q.mu.Unlock()

	if saveWatched {
		if err := q.saveWatched(ctx, watched); err != nil {
			logger.WithField("error", err.Error()).Warn("Failed to save how long queues have been watched")
			q.mu.Lock()
			q.watchedDirty = true
			q.mu.Unlock()
		}
	}

	failed := 0
	for userID, habit := range toSave {
		if err := q.save(ctx, userID, habit); err != nil {
			failed++
			q.mu.Lock()
			if w := q.players[userID]; w != nil {
				w.dirty = true
			}
			q.mu.Unlock()
		}
	}
	if failed > 0 {
		logger.WithField("players", failed).Warn("Failed to save queue habits")
	}
}

// run watches until ctx ends. It does nothing while the switch is off.
func (q *CombatQueuePredictor) run(ctx context.Context, logger runtime.Logger, nk *RuntimeGoNakamaModule) {
	q.load = func(ctx context.Context, userID string, now time.Time) (QueueHabit, error) {
		return loadQueueHabit(ctx, nk, userID, now)
	}
	q.save = func(ctx context.Context, userID string, habit QueueHabit) error {
		return StorableWrite(ctx, nk, userID, &habit)
	}
	q.loadWatched = func(ctx context.Context) (time.Duration, error) {
		w := QueueWatched{}
		if err := StorableRead(ctx, nk, SystemUserID, &w, false); err != nil && status.Code(err) != codes.NotFound {
			return 0, err
		}
		return time.Duration(w.Seconds * float64(time.Second)), nil
	}
	q.saveWatched = func(ctx context.Context, watched time.Duration) error {
		return StorableWrite(ctx, nk, SystemUserID, &QueueWatched{Seconds: watched.Seconds()})
	}
	ticker := time.NewTicker(queuePredictorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ServiceSettings().Matchmaking.EnableCombatEarlyStart {
				online := onlineQueuePlayers(ctx, nk)
				q.Observe(ctx, logger, online, time.Now().UTC())
			} else {
				q.Stop(ctx, logger, time.Now().UTC())
			}
		}
	}
}

// recordQueueChoice tells the predictor, if it is on, what a player queued for
// and with which party.
func recordQueueChoice(userID, groupID uuid.UUID, mode evr.Symbol, lobbyGroup *LobbyGroup, isLeader bool) {
	if !ServiceSettings().Matchmaking.EnableCombatEarlyStart {
		return
	}
	sbmm := globalSkillBasedMatchmaker.Load()
	if sbmm == nil || sbmm.queuePredictor == nil {
		return
	}
	var party []string
	if lobbyGroup != nil {
		for _, member := range lobbyGroup.List() {
			party = append(party, member.Presence.GetUserId())
		}
	}
	now := time.Now().UTC()
	sbmm.queuePredictor.RecordQueue(userID.String(), groupID.String(), mode, party, now)
	// A tablet party's members never send a find: the leader queues for them.
	if isLeader && lobbyGroup.IsTablet() {
		for _, member := range party {
			if member != userID.String() {
				sbmm.queuePredictor.RecordQueue(member, groupID.String(), mode, party, now)
			}
		}
	}
}

// loadQueueHabit is the player's stored habit. Without one, it starts from which
// modes they finished matches in (kept 90 days in player_match_results).
func loadQueueHabit(ctx context.Context, nk runtime.NakamaModule, userID string, now time.Time) (QueueHabit, error) {
	habit := QueueHabit{}
	err := StorableRead(ctx, nk, userID, &habit, false)
	if err == nil {
		return habit, nil
	}
	if status.Code(err) != codes.NotFound {
		return QueueHabit{}, err
	}
	habit = QueueHabit{UpdatedAt: now}
	mc := globalMongoClient.Load()
	if mc == nil {
		return habit, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cursor, err := mc.Database(matchDataDatabaseName).Collection(playerMatchResultsCollectionName).Find(ctx,
		bson.M{"user_id": userID, "mode": bson.M{"$in": bson.A{evr.ModeCombatPublic.String(), evr.ModeArenaPublic.String()}}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(queueHabitSeedMatches))
	if err != nil {
		return QueueHabit{}, err
	}
	var results []PlayerMatchResult
	if err := cursor.All(ctx, &results); err != nil {
		return QueueHabit{}, err
	}
	habit.add(queueHabitFromResults(results, now))
	return habit, nil
}

// queueHabitFromResults counts finished matches as picks of their mode. They say
// nothing of how long the player was idle, so they do not count as queues.
func queueHabitFromResults(results []PlayerMatchResult, now time.Time) QueueHabit {
	h := QueueHabit{}
	for _, r := range results {
		weight := queueHabitDecay(now.Sub(r.CreatedAt))
		switch r.Mode {
		case evr.ModeCombatPublic.String():
			h.CombatPicks += weight
		case evr.ModeArenaPublic.String():
			h.OtherPicks += weight
		}
	}
	return h
}

// onlineQueuePlayers lists the players with a game session on this node.
func onlineQueuePlayers(ctx context.Context, nk *RuntimeGoNakamaModule) []onlinePlayer {
	seen := make(map[uuid.UUID]string)
	nk.sessionRegistry.Range(func(session Session) bool {
		if session.Format() != SessionFormatEVR || session.UserID().IsNil() {
			return true
		}
		// A game server's session is its operator's account, not a player.
		server := PresenceStream{Mode: StreamModeGameServer, Subject: session.ID(), Label: StreamLabelMatchService}
		if nk.tracker.GetLocalBySessionIDStreamUserID(session.ID(), server, session.UserID()) != nil {
			return true
		}
		if params, ok := LoadParams(session.Context()); ok && params.profile != nil {
			if groupID := params.profile.GetActiveGroupID(); !groupID.IsNil() {
				seen[session.UserID()] = groupID.String()
			}
		}
		return true
	})

	queued := make(map[string]map[uuid.UUID]bool) // group id -> users queued in it, true for combat
	freeMatch := make(map[string]bool)            // match id -> it is a social lobby
	online := make([]onlinePlayer, 0, len(seen))
	for userID, groupID := range seen {
		if _, ok := queued[groupID]; !ok {
			users := make(map[uuid.UUID]bool)
			for _, p := range nk.tracker.ListByStream(PresenceStream{Mode: StreamModeMatchmaking, Subject: uuid.FromStringOrNil(groupID)}, true, true) {
				var params struct {
					Mode evr.Symbol `json:"mode"`
				}
				// An unreadable status still means queued, for a mode unknown.
				_ = json.Unmarshal([]byte(p.GetStatus()), &params)
				users[p.UserID] = params.Mode == evr.ModeCombatPublic
			}
			queued[groupID] = users
		}
		p := onlinePlayer{UserID: userID.String(), GroupID: groupID}
		if combat, ok := queued[groupID][userID]; ok {
			p.Activity, p.Combat = queueActivityQueued, combat
		} else {
			for _, presence := range nk.tracker.ListByStream(PresenceStream{Mode: StreamModeService, Subject: userID, Label: StreamLabelMatchService}, true, true) {
				matchID := MatchIDFromStringOrNil(presence.GetStatus())
				if matchID.IsNil() {
					continue
				}
				free, known := freeMatch[matchID.String()]
				if !known {
					// A match that is gone leaves the player free.
					label, err := MatchLabelByID(ctx, nk, matchID)
					free = err != nil || label.Mode == evr.ModeSocialPublic || label.Mode == evr.ModeSocialPrivate
					freeMatch[matchID.String()] = free
				}
				if !free {
					p.Activity = queueActivityInMatch
				}
			}
		}
		online = append(online, p)
	}
	return online
}
