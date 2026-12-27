package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Server mutes: a guild enforcer mutes a player's voice on the game servers that can do it (/mute-player).
//
// A mute is per guild, like every other enforcement action, and is enforced by the game server itself:
// atlas sends GameServerMuteEntrants to a server that registered GameServerFeatureServerMute (the Rust
// server), which then drops that entrant's voice for everyone. A stock server has no such message and
// is never sent one, so a mute does nothing in its matches.
//
// The mute is applied live to the match the player is in when it is issued or lifted, and again
// whenever the player joins a match (lobbyEntrantConnected). The game server does not know when a mute
// ends, so atlas unmutes the player when it expires (scheduleServerMuteExpiry).

const (
	StorageCollectionServerMutes = "ServerMutes"
	StorageKeyServerMutes        = "journal"

	// GameServerFeatureServerMute is the feature a game server registers to say it understands
	// GameServerMuteEntrants and mutes voice itself.
	GameServerFeatureServerMute = "server_mute"

	// ServerMuteMaxDuration is the longest a single /mute-player can last. Every mute expires; a
	// longer one is a suspension, which is /kick-player's job.
	ServerMuteMaxDuration = 30 * 24 * time.Hour

	// serverMuteRecordsKept bounds the journal; the oldest records are dropped first.
	serverMuteRecordsKept = 50
)

// ServerMuteRecord is one /mute-player. It is active from CreatedAt until ExpiresAt or LiftedAt.
type ServerMuteRecord struct {
	ID              string    `json:"id"`
	GroupID         string    `json:"group_id"`
	IssuerUserID    string    `json:"issuer_user_id"`
	IssuerDiscordID string    `json:"issuer_discord_id"`
	Reason          string    `json:"reason,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	// AllowPrivate leaves the player able to speak in private matches.
	AllowPrivate bool      `json:"allow_private,omitempty"`
	LiftedAt     time.Time `json:"lifted_at,omitzero"`
	LiftedBy     string    `json:"lifted_by,omitempty"`
}

func (r *ServerMuteRecord) IsActive(now time.Time) bool {
	return r != nil && r.LiftedAt.IsZero() && now.Before(r.ExpiresAt)
}

// AppliesIn reports whether the mute silences the player in the match with this label.
func (r *ServerMuteRecord) AppliesIn(label *MatchLabel) bool {
	if r == nil || label == nil {
		return false
	}
	if r.AllowPrivate && label.IsPrivate() {
		return false
	}
	return true
}

// ServerMuteJournal is a user's server mutes in every guild. It is private: only the server reads or
// writes it.
type ServerMuteJournal struct {
	UserID  string             `json:"user_id"`
	Records []ServerMuteRecord `json:"records"`
	version string
}

func NewServerMuteJournal(userID string) *ServerMuteJournal {
	return &ServerMuteJournal{UserID: userID, version: "*"}
}

func (j *ServerMuteJournal) StorageMeta() StorableMetadata {
	return StorableMetadata{
		Collection:      StorageCollectionServerMutes,
		Key:             StorageKeyServerMutes,
		PermissionRead:  runtime.STORAGE_PERMISSION_NO_READ,
		PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE,
		Version:         j.version,
	}
}

func (j *ServerMuteJournal) SetStorageMeta(meta StorableMetadata) {
	j.UserID = meta.UserID
	j.version = meta.Version
}

func (j ServerMuteJournal) GetStorageVersion() string {
	return j.version
}

// Active is the guild's active mute with the latest expiry, or nil.
func (j *ServerMuteJournal) Active(groupID string, now time.Time) *ServerMuteRecord {
	var best *ServerMuteRecord
	for i := range j.Records {
		r := &j.Records[i]
		if r.GroupID == groupID && r.IsActive(now) && (best == nil || r.ExpiresAt.After(best.ExpiresAt)) {
			best = r
		}
	}
	return best
}

// Add records a new mute in the guild. It replaces (lifts) any active one there, so the latest
// /mute-player is the one in force.
func (j *ServerMuteJournal) Add(groupID, issuerUserID, issuerDiscordID, reason string, duration time.Duration, allowPrivate bool, now time.Time) ServerMuteRecord {
	j.Lift(groupID, issuerUserID, now)
	r := ServerMuteRecord{
		ID:              uuid.Must(uuid.NewV4()).String(),
		GroupID:         groupID,
		IssuerUserID:    issuerUserID,
		IssuerDiscordID: issuerDiscordID,
		Reason:          reason,
		CreatedAt:       now.UTC(),
		ExpiresAt:       now.Add(duration).UTC(),
		AllowPrivate:    allowPrivate,
	}
	j.Records = append(j.Records, r)
	if n := len(j.Records); n > serverMuteRecordsKept {
		j.Records = slices.Clone(j.Records[n-serverMuteRecordsKept:])
	}
	return r
}

// Lift ends the guild's active mutes and returns how many it ended.
func (j *ServerMuteJournal) Lift(groupID, byUserID string, now time.Time) int {
	n := 0
	for i := range j.Records {
		r := &j.Records[i]
		if r.GroupID == groupID && r.IsActive(now) {
			r.LiftedAt = now.UTC()
			r.LiftedBy = byUserID
			n++
		}
	}
	return n
}

// gameServerMutesVoice reports whether the match's game server mutes voice itself.
func gameServerMutesVoice(label *MatchLabel) bool {
	return label != nil && label.GameServer != nil && slices.Contains(label.GameServer.Features, GameServerFeatureServerMute)
}

// LoadServerMuteJournal reads the user's journal; a user with none gets an empty one.
func LoadServerMuteJournal(ctx context.Context, nk runtime.NakamaModule, userID string) (*ServerMuteJournal, error) {
	j := NewServerMuteJournal(userID)
	if err := StorableRead(ctx, nk, userID, j, false); err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	return j, nil
}

// activeServerMute is the user's mute in force in the match with this label, or nil.
func activeServerMute(ctx context.Context, nk runtime.NakamaModule, userID string, label *MatchLabel) (*ServerMuteRecord, error) {
	if label == nil {
		return nil, nil
	}
	j, err := LoadServerMuteJournal(ctx, nk, userID)
	if err != nil {
		return nil, err
	}
	r := j.Active(label.GetGroupID().String(), time.Now())
	if !r.AppliesIn(label) {
		return nil, nil
	}
	return r, nil
}

// sendServerMute tells the match's game server to mute or unmute the entrants. It does nothing for a
// server without GameServerFeatureServerMute.
func sendServerMute(registry SessionRegistry, label *MatchLabel, muted bool, entrantIDs ...uuid.UUID) error {
	if !gameServerMutesVoice(label) || len(entrantIDs) == 0 {
		return nil
	}
	ws, ok := registry.Get(label.GameServer.SessionID).(*sessionWS)
	if !ok || ws == nil {
		return ErrServerSessionNotFound
	}
	return ws.SendEvr(evr.NewGameServerMuteEntrants(muted, entrantIDs...))
}

// serverMuteExpiryGrace is how long after ExpiresAt the unmute runs, so the mute no longer reads as active.
const serverMuteExpiryGrace = 250 * time.Millisecond

// serverMuteExpiries holds one timer per player and guild whose mute a game server was sent.
var serverMuteExpiries = struct {
	sync.Mutex
	timers map[string]*time.Timer
}{timers: map[string]*time.Timer{}}

// scheduleServerMuteExpiry unmutes the player in the matches they are in when the mute expires. It reads the
// journal again then, so a mute that was replaced meanwhile stays in force (and is scheduled anew). A later call
// for the same player and guild replaces the timer. Timers are not kept across a restart of
// atlas: a mute that ends after one is held by the game server until the player leaves or it is lifted by hand.
func scheduleServerMuteExpiry(logger *zap.Logger, nk runtime.NakamaModule, registry SessionRegistry, userID, groupID string, expiresAt time.Time) {
	key := userID + "/" + groupID
	serverMuteExpiries.Lock()
	defer serverMuteExpiries.Unlock()
	if t := serverMuteExpiries.timers[key]; t != nil {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(expiresAt)+serverMuteExpiryGrace, func() {
		serverMuteExpiries.Lock()
		if serverMuteExpiries.timers[key] == timer {
			delete(serverMuteExpiries.timers, key)
		}
		serverMuteExpiries.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := applyServerMuteLive(ctx, logger, nk, registry, userID, groupID); err != nil && logger != nil {
			logger.Warn("Failed to lift an expired server mute", zap.String("uid", userID), zap.Error(err))
		}
	})
	serverMuteExpiries.timers[key] = timer
}

// serverMuteMatchResult is what applying a mute did in one of the player's matches.
type serverMuteMatchResult struct {
	MatchID     MatchID
	Supported   bool // the game server mutes voice itself
	Muted       bool // the player is now muted there
	OtherGuild  bool // the match belongs to another guild, so this guild's mute does not touch it
	EntrantSent int
}

// applyServerMuteLive brings every match the user is in now in line with their mutes: muted where a
// mute applies, unmuted where none does. Only matches of the guild are touched (guild isolation).
func applyServerMuteLive(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, registry SessionRegistry, userID, groupID string) ([]serverMuteMatchResult, error) {
	presences, err := nk.StreamUserList(StreamModeService, userID, "", StreamLabelMatchService, false, true)
	if err != nil {
		return nil, err
	}
	journal, err := LoadServerMuteJournal(ctx, nk, userID)
	if err != nil {
		return nil, err
	}
	record := journal.Active(groupID, time.Now())

	seen := map[MatchID]bool{}
	var results []serverMuteMatchResult
	var errs error
	for _, p := range presences {
		matchID := MatchIDFromStringOrNil(p.GetStatus())
		if matchID.IsNil() || seen[matchID] {
			continue
		}
		seen[matchID] = true
		label, err := MatchLabelByID(ctx, nk, matchID)
		if err != nil || label == nil {
			continue
		}
		res := serverMuteMatchResult{MatchID: matchID, Supported: gameServerMutesVoice(label)}
		if label.GetGroupID().String() != groupID {
			res.OtherGuild = true
			results = append(results, res)
			continue
		}
		res.Muted = record.AppliesIn(label)
		if res.Supported {
			entrants, err := serverMuteEntrantIDs(ctx, nk, matchID, userID)
			if err != nil {
				errs = errors.Join(errs, err)
			} else if err := sendServerMute(registry, label, res.Muted, entrants...); err != nil {
				errs = errors.Join(errs, fmt.Errorf("match %s: %w", matchID, err))
			} else {
				res.EntrantSent = len(entrants)
				if res.Muted && len(entrants) > 0 {
					scheduleServerMuteExpiry(logger, nk, registry, userID, groupID, record.ExpiresAt)
				}
			}
		}
		if logger != nil {
			logger.Info("Applied server mute to a live match", zap.String("uid", userID), zap.String("mid", matchID.String()),
				zap.Bool("muted", res.Muted), zap.Bool("supported", res.Supported), zap.Int("entrants", res.EntrantSent))
		}
		results = append(results, res)
	}
	return results, errs
}

// serverMuteEntrantIDs is the user's entrant ids in the match.
func serverMuteEntrantIDs(ctx context.Context, nk runtime.NakamaModule, matchID MatchID, userID string) ([]uuid.UUID, error) {
	presences, err := GetMatchPresences(ctx, nk, matchID)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, p := range presences {
		if p != nil && p.UserID.String() == userID && !p.EntrantID.IsNil() {
			ids = append(ids, p.EntrantID)
		}
	}
	return ids, nil
}

// serverMuteEntrant is an entrant the game server just accepted.
type serverMuteEntrant struct {
	EntrantID uuid.UUID
	UserID    string
}

// muteEntrantsOnJoin sends the game server a mute for each accepted entrant whose mute applies in
// the match. It runs after the accept, off the admission path.
func muteEntrantsOnJoin(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, registry SessionRegistry, label *MatchLabel, entrants []serverMuteEntrant) {
	if !gameServerMutesVoice(label) {
		return
	}
	var muted []uuid.UUID
	expiries := map[string]time.Time{}
	for _, e := range entrants {
		r, err := activeServerMute(ctx, nk, e.UserID, label)
		if err != nil {
			logger.Warn("Failed to read server mutes for a joining player", zap.String("uid", e.UserID), zap.Error(err))
			continue
		}
		if r != nil {
			muted = append(muted, e.EntrantID)
			expiries[e.UserID] = r.ExpiresAt
		}
	}
	if len(muted) == 0 {
		return
	}
	if err := sendServerMute(registry, label, true, muted...); err != nil {
		logger.Warn("Failed to send server mute for joining players", zap.Error(err))
		return
	}
	for userID, expiresAt := range expiries {
		scheduleServerMuteExpiry(logger, nk, registry, userID, label.GetGroupID().String(), expiresAt)
	}
	logger.Info("Server-muted joining players", zap.Int("count", len(muted)))
}
