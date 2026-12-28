package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

// Matches that outlive a restart.
//
// A match is played between the games and their game server; this process only keeps the books. A game server with the
// "resume_match" feature goes on with its match when its connection here is lost, and comes back with it. The books are in
// this process's memory, so they are stored when the match starts and whenever somebody joins, and opened again, under the
// same match ID, when the server that hosts the match says so.
//
// The steps: the server connects with resume=1 in its address and is told that this Atlas can do it; it sends
// GameServerResumeMatch and is answered; it registers, and gets a match made from what was stored in the place of a parking
// match. Its players are seated in it at once, under the sessions they had. Those sessions are gone. When a player's login
// is given back (evr_login_restore.go), their new session takes the seat over. The game is told nothing.

const (
	// RunningMatchCollection holds one object per match that is running on a server that can resume it, owned by the system
	// user, which no client can read or write.
	RunningMatchCollection = "RunningMatches"
	// FeatureResumeMatch is the feature of a game server that goes on without this process and comes back.
	FeatureResumeMatch = "resume_match"

	// maxRunningMatchAge is how long a match can be resumed after somebody last joined it.
	maxRunningMatchAge     = 24 * time.Hour
	runningMatchPruneEvery = time.Hour

	matchParamResume     = "resume"
	metadataResumedEntry = "resumed_entrant"
)

// runningMatch is what is stored of a match: its label, and everybody who joined it, as they last did.
type runningMatch struct {
	Label    *MatchLabel         `json:"label"`
	Entrants []*EvrMatchPresence `json:"entrants"`
}

// only leaves the entrants that the game server still has.
func (r *runningMatch) only(entrantIDs []uuid.UUID) *runningMatch {
	here := make(map[uuid.UUID]struct{}, len(entrantIDs))
	for _, id := range entrantIDs {
		here[id] = struct{}{}
	}
	left := &runningMatch{Label: r.Label}
	for _, e := range r.Entrants {
		if _, ok := here[e.EntrantID]; ok {
			left.Entrants = append(left.Entrants, e)
		}
	}
	return left
}

// labelWithEntrants is the stored label with everybody who joined in it, for what looks a player up in a match that is
// over by now.
func (r *runningMatch) labelWithEntrants() *MatchLabel {
	label := r.Label
	label.presenceMap = make(map[string]*EvrMatchPresence, len(r.Entrants))
	for _, e := range r.Entrants {
		label.presenceMap[e.GetSessionId()] = e
	}
	label.rebuildCache()
	return label
}

// runningMatchWriter writes the running matches in the background: the match loop must not wait for the database. Only the
// last state of a match is written, and in order.
type runningMatchWriter struct {
	sync.Mutex
	pending map[uuid.UUID]string // the object by match, "" to delete it
	busy    bool
}

var runningMatches = &runningMatchWriter{pending: make(map[uuid.UUID]string)}

func (w *runningMatchWriter) put(logger runtime.Logger, nk runtime.NakamaModule, id uuid.UUID, value string) {
	w.Lock()
	defer w.Unlock()
	w.pending[id] = value
	if w.busy {
		return
	}
	w.busy = true
	go w.run(logger, nk)
}

func (w *runningMatchWriter) run(logger runtime.Logger, nk runtime.NakamaModule) {
	for {
		w.Lock()
		if len(w.pending) == 0 {
			w.busy = false
			w.Unlock()
			return
		}
		batch := w.pending
		w.pending = make(map[uuid.UUID]string)
		w.Unlock()

		for id, value := range batch {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var err error
			if value == "" {
				err = nk.StorageDelete(ctx, []*runtime.StorageDelete{{Collection: RunningMatchCollection, Key: id.String(), UserID: SystemUserID}})
			} else {
				_, err = nk.StorageWrite(ctx, []*runtime.StorageWrite{{
					Collection:      RunningMatchCollection,
					Key:             id.String(),
					UserID:          SystemUserID,
					Value:           value,
					PermissionRead:  runtime.STORAGE_PERMISSION_NO_READ,
					PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE,
				}})
			}
			cancel()
			if err != nil {
				logger.WithFields(map[string]any{"mid": id.String(), "error": err}).Warn("Failed to store a running match; a restart will cost it its place here")
			}
		}
	}
}

// resumable is whether the match's server goes on without this process.
func (s *MatchLabel) resumable() bool {
	return s.LobbyType != UnassignedLobby && s.GameServer != nil && slices.Contains(s.GameServer.Features, FeatureResumeMatch)
}

// running is what is stored of the match now.
func (s *MatchLabel) running() *runningMatch {
	if s.everEntrants == nil {
		s.everEntrants = make(map[evr.EvrId]*EvrMatchPresence)
	}
	for _, p := range s.presenceMap {
		s.everEntrants[p.EvrID] = p
	}
	r := &runningMatch{Label: s, Entrants: make([]*EvrMatchPresence, 0, len(s.everEntrants))}
	for _, p := range s.everEntrants {
		r.Entrants = append(r.Entrants, p)
	}
	return r
}

// storeRunningMatch keeps the match for a restart. Called from the match loop.
func storeRunningMatch(logger runtime.Logger, nk runtime.NakamaModule, state *MatchLabel) {
	if _, ok := nk.(*RuntimeGoNakamaModule); !ok || !state.levelLoaded || !state.resumable() {
		return
	}
	data, err := json.Marshal(state.running())
	if err != nil {
		logger.WithField("error", err).Warn("Failed to marshal a running match")
		return
	}
	runningMatches.put(logger, nk, state.ID.UUID, string(data))
}

// forgetRunningMatch is for a match that its server has ended.
func (p *EvrPipeline) forgetRunningMatch(matchID MatchID) {
	runningMatches.put(p.runtimeLogger, p.nk, matchID.UUID, "")
}

func loadRunningMatch(ctx context.Context, nk runtime.NakamaModule, matchID MatchID) (*runningMatch, error) {
	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{{Collection: RunningMatchCollection, Key: matchID.UUID.String(), UserID: SystemUserID}})
	if err != nil {
		return nil, fmt.Errorf("failed to read running match: %w", err)
	}
	if len(objs) == 0 {
		return nil, ErrMatchNotFound
	}
	r := &runningMatch{}
	if err := json.Unmarshal([]byte(objs[0].GetValue()), r); err != nil {
		return nil, fmt.Errorf("failed to unmarshal running match: %w", err)
	}
	if r.Label == nil || r.Label.GameServer == nil {
		return nil, ErrMatchNotFound
	}
	// A match is found under this node's name, whatever it was called when the match began.
	r.Label.ID = matchID
	return r, nil
}

// startRunningMatchPrune deletes what is left of matches that nobody can resume any more, now and every hour.
func (p *EvrPipeline) startRunningMatchPrune(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(runningMatchPruneEvery)
		defer ticker.Stop()
		for {
			if _, err := p.db.ExecContext(ctx, "DELETE FROM storage WHERE collection = $1 AND user_id = $2 AND update_time < $3",
				RunningMatchCollection, SystemUserID, time.Now().Add(-maxRunningMatchAge)); err != nil {
				p.logger.Warn("Failed to prune the running matches", zap.Error(err))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// greetResumingServer answers resume=1 in a game server's address: this Atlas can take a running match back. It is a message
// and not a header of the upgrade, because a proxy that accepts the socket itself does not pass those headers on.
func greetResumingServer(logger *zap.Logger, session Session) {
	if err := SendEVRMessages(session, false, &evr.GameServerResumeMatchResult{Ready: true}); err != nil {
		logger.Warn("Failed to tell a game server that it can bring its match back", zap.Error(err))
	}
}

// gameServerResumeMatch answers a game server that still hosts a match. What it says is taken for the match's player list
// only as far as this process seated those players itself, and only from the operator whose server the match was on.
func (p *EvrPipeline) gameServerResumeMatch(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.GameServerResumeMatch)
	if !ok {
		return fmt.Errorf("expected *evr.GameServerResumeMatch, got %T", in)
	}
	params, ok := LoadParams(ctx)
	if !ok {
		return errors.New("session parameters not found")
	}
	logger = logger.With(zap.String("mid", request.LobbyID.String()))

	result := &evr.GameServerResumeMatchResult{}
	resume, err := p.resumableMatch(ctx, session, request)
	switch {
	case err == nil:
		params.resumeMatch = resume
		result.OK = true
	case errors.Is(err, errResumeLater):
		result.Retry, result.Reason = true, err.Error()
	default:
		result.Reason = err.Error()
	}
	logger.Info("Game server came back with a match", zap.Bool("ok", result.OK), zap.Bool("retry", result.Retry), zap.String("reason", result.Reason), zap.Int("entrants", len(request.EntrantIDs)))
	return session.SendEvr(result)
}

// errResumeLater is an answer that may be another one in a while.
var errResumeLater = errors.New("not yet")

func (p *EvrPipeline) resumableMatch(ctx context.Context, session *sessionWS, request *evr.GameServerResumeMatch) (*runningMatch, error) {
	matchID, err := NewMatchID(request.LobbyID, p.node)
	if err != nil {
		return nil, err
	}
	// Until the guilds are read nobody is in a guild, and a registration fails.
	if p.guildGroupRegistry.Length() == 0 {
		return nil, fmt.Errorf("%w: starting", errResumeLater)
	}
	// The match may still be here: its server's old socket was not found dead yet, or the match is being closed.
	if match, err := p.nk.MatchGet(ctx, matchID.String()); err != nil || match != nil {
		return nil, fmt.Errorf("%w: the match is still open", errResumeLater)
	}
	stored, err := loadRunningMatch(ctx, p.nk, matchID)
	if errors.Is(err, ErrMatchNotFound) {
		return nil, errors.New("unknown match")
	} else if err != nil {
		return nil, fmt.Errorf("%w: %w", errResumeLater, err)
	}
	if operator := stored.Label.GameServer.OperatorID; operator.IsNil() || operator != session.UserID() {
		return nil, errors.New("another operator's match")
	}
	return stored.only(request.EntrantIDs), nil
}

// resumeFrom makes a new match's state the stored match. The game server is the one that came back.
func (s *MatchLabel) resumeFrom(stored *runningMatch) {
	was := stored.Label
	s.Open, s.LockedAt = was.Open, was.LockedAt
	s.LobbyType, s.Mode, s.Level = was.LobbyType, was.Mode, was.Level
	s.GameState, s.GameStatus = was.GameState, was.GameStatus
	s.TeamSize, s.MaxSize, s.PlayerLimit = was.TeamSize, was.MaxSize, was.PlayerLimit
	if was.RequiredFeatures != nil {
		s.RequiredFeatures = was.RequiredFeatures
	}
	s.GroupID, s.SpawnedBy, s.Owner, s.Classification = was.GroupID, was.SpawnedBy, was.Owner, was.Classification
	s.StartTime, s.CreatedAt, s.Description = was.StartTime, was.CreatedAt, was.Description
	s.SessionSettings = was.SessionSettings
	if was.TeamAlignments != nil {
		s.TeamAlignments = was.TeamAlignments
	}
	s.levelLoaded = true // the server is playing it

	s.resumedEntrants = make(map[string]struct{}, len(stored.Entrants))
	for _, e := range stored.Entrants {
		sid := e.GetSessionId()
		s.presenceMap[sid] = e
		s.joinTimestamps[sid] = time.Now()
		s.resumedEntrants[sid] = struct{}{}
	}
}

// resumeEntrant gives the seat of a player of a resumed match to the session they came back with. The entrant ID stays: it
// is what the game server knows them by.
func (s *MatchLabel) resumeEntrant(back *EvrMatchPresence) (*EvrMatchPresence, bool) {
	for sid := range s.resumedEntrants {
		old := s.presenceMap[sid]
		if old == nil || old.EvrID != back.EvrID || old.UserID != back.UserID {
			continue
		}
		seat := *old
		seat.Node, seat.SessionID, seat.LoginSessionID = back.Node, back.SessionID, back.LoginSessionID
		seat.ClientIP, seat.ClientPort, seat.SessionExpiry = back.ClientIP, back.ClientPort, back.SessionExpiry

		newSID := seat.GetSessionId()
		joined := s.joinTimestamps[sid]
		s.dropResumedEntrant(sid)
		s.presenceMap[newSID] = &seat
		s.joinTimestamps[newSID] = joined
		return &seat, true
	}
	return nil, false
}

// dropResumedEntrant empties the seat of a player whose session has not come back. No session leaves with it, so nothing
// else would.
func (s *MatchLabel) dropResumedEntrant(sid string) {
	delete(s.resumedEntrants, sid)
	delete(s.presenceMap, sid)
	delete(s.joinTimestamps, sid)
	delete(s.joinTimeMilliseconds, sid)
	s.rebuildCache()
}

// SignalRemoveResumedEntrantPayload names a player who left the game server.
type SignalRemoveResumedEntrantPayload struct {
	EntrantID uuid.UUID `json:"entrant_id"`
	Code      int32     `json:"code,omitempty"` // rtapi.LobbyEntrantRemovedMessage_Code
}

func (s *MatchLabel) removeResumedEntrant(entrantID uuid.UUID) bool {
	for sid := range s.resumedEntrants {
		if e := s.presenceMap[sid]; e != nil && e.EntrantID == entrantID {
			s.dropResumedEntrant(sid)
			return true
		}
	}
	return false
}

// restoreRunningMatch opens the match again for the server that just registered, and seats those of its players whose login
// is back already.
func (p *EvrPipeline) restoreRunningMatch(logger *zap.Logger, server runtime.Presence, resume *runningMatch) error {
	matchID, err := newGameServerMatch(NewRuntimeGoLogger(logger), p.nk, server, resume)
	if err != nil {
		return err
	}
	logger.Info("Match resumed", zap.String("mid", matchID.UUID.String()), zap.String("mode", resume.Label.Mode.String()), zap.Int("entrants", len(resume.Entrants)))
	for _, e := range resume.Entrants {
		p.resumedPlayers.Store(e.EvrID, *matchID)
	}
	// After the Store: a login that is given back from here on finds the match itself.
	for _, e := range resume.Entrants {
		stream := PresenceStream{Mode: StreamModeService, Subject: e.UserID, Label: StreamLabelLoginService}
		for _, sid := range p.nk.tracker.ListLocalSessionIDByStream(stream) {
			if session, ok := p.sessionRegistry.Get(sid).(*sessionWS); ok {
				go p.rejoinResumedMatch(logger, session)
			}
		}
	}
	return nil
}

// rejoinResumedMatch seats a player whose login was given back in the match they never left. A game that logged in anew was
// started anew, and is in no match.
func (p *EvrPipeline) rejoinResumedMatch(logger *zap.Logger, session *sessionWS) {
	ctx := session.Context()
	params, ok := LoadParams(ctx)
	if !ok || params.loginSession == nil || params.loginID.IsNil() || params.loginID == params.loginSession.id {
		return
	}
	matchID, ok := p.resumedPlayers.Load(params.xpID)
	if !ok {
		return
	}
	logger = logger.With(zap.String("mid", matchID.UUID.String()), zap.String("uid", session.UserID().String()), zap.String("sid", session.ID().String()))

	label, err := MatchLabelByID(ctx, p.nk, matchID)
	if err != nil {
		if errors.Is(err, ErrMatchNotFound) {
			p.resumedPlayers.Delete(params.xpID)
		}
		return
	}
	if label.GameServer == nil {
		return
	}
	server, ok := p.sessionRegistry.Get(label.GameServer.SessionID).(*sessionWS)
	if !ok {
		return
	}

	metadata := EntrantMetadata{Presence: &EvrMatchPresence{
		Node:           p.node,
		SessionID:      session.ID(),
		LoginSessionID: params.loginSession.ID(),
		UserID:         session.UserID(),
		Username:       session.Username(),
		EvrID:          params.xpID,
		ClientIP:       session.ClientIP(),
		ClientPort:     session.ClientPort(),
		SessionExpiry:  session.Expiry(),
	}}.ToMatchMetadata()
	metadata[metadataResumedEntry] = "true"
	found, allowed, isNew, reason, _, _ := p.nk.matchRegistry.JoinAttempt(ctx, matchID.UUID, matchID.Node, session.UserID(), session.ID(), session.Username(), session.Expiry(), nil, session.ClientIP(), session.ClientPort(), p.node, metadata)
	if !found || !allowed || !isNew {
		logger.Info("Player not seated in their resumed match", zap.Bool("found", found), zap.String("reason", reason))
		return
	}
	p.resumedPlayers.Delete(params.xpID)

	seat := &EvrMatchPresence{}
	if err := json.Unmarshal([]byte(reason), seat); err != nil {
		logger.Error("Failed to unmarshal match presence", zap.Error(err))
		return
	}
	stream := PresenceStream{Mode: StreamModeEntrant, Subject: seat.EntrantID, Label: seat.Node}
	if !p.nk.tracker.Update(ctx, session.ID(), stream, session.UserID(), PresenceMeta{Format: SessionFormatEVR, Username: seat.Username, Status: seat.String()}) {
		logger.Warn("Failed to track the entrant of a resumed match")
		return
	}
	// The rest is what the game server's word that a player is there does. Its answer tells the server what it knows.
	if err := p.lobbyEntrantConnected(logger, server, &rtapi.Envelope{Message: &rtapi.Envelope_LobbyEntrantConnected{
		LobbyEntrantConnected: &rtapi.LobbyEntrantsConnectedMessage{LobbySessionId: matchID.UUID.String(), EntrantIds: []string{seat.EntrantID.String()}},
	}}); err != nil {
		logger.Warn("Failed to connect the entrant of a resumed match", zap.Error(err))
		return
	}
	logger.Info("Player is back in their resumed match")
}
