package server

// Live profile refresh: when a player's cosmetics change while they are in game (the asset site gives or takes an
// item, or an item becomes owned by everyone), each login session they have open gets its profile again, as the
// login flow sends it (loggedInUserProfileRequest): the session's cached EVRProfile is reloaded (the wallet holds the
// ownership keys), the server profile is rebuilt and stored, and LoggedInUserProfileSuccess is pushed. The game takes
// the unlocks from that message, so the booth shows the change without a restart.
//
// Login sessions are found the way friend presence finds them: the status stream of the player's user id.

import (
	"context"
	"time"

	"github.com/gofrs/uuid/v5"
	"go.uber.org/zap"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

// profileRefreshTimeout bounds one refresh (all of a player's sessions).
const profileRefreshTimeout = 15 * time.Second

// refreshSessionProfile reloads one login session's profile and pushes it. False when the session has no parameters
// (not logged in) or a step failed (logged).
func refreshSessionProfile(ctx context.Context, logger *zap.Logger, nk *RuntimeGoNakamaModule, ws *sessionWS, profile *EVRProfile) bool {
	params, ok := LoadParams(ws.Context())
	if !ok || params == nil || params.profile == nil {
		return false
	}
	userID := ws.userID.String()
	// Swapped in place, as the game server's loadout save and the equip event do from their own goroutines.
	params.profile = profile
	StoreParams(ws.Context(), params)
	groupID := profile.GetActiveGroupID().String()
	modes := []evr.Symbol{evr.ModeArenaPublic, evr.ModeCombatPublic}
	serverProfile, err := UserServerProfileFromParameters(ctx, logger, nk.db, nk, params, groupID, modes, 0)
	if err != nil {
		logger.Warn("Live profile refresh: server profile failed", zap.String("uid", userID), zap.Error(err))
		return false
	}
	if err := ServerProfileStore(ctx, nk, userID, serverProfile); err != nil {
		logger.Warn("Live profile refresh: server profile not stored", zap.String("uid", userID), zap.Error(err))
	}
	clientProfile := NewClientProfile(ctx, profile, serverProfile)
	if err := SendEVRMessages(ws, false, evr.NewLoggedInUserProfileSuccess(params.xpID, clientProfile, serverProfile)); err != nil {
		logger.Warn("Live profile refresh: send failed", zap.String("uid", userID), zap.Error(err))
		return false
	}
	return true
}

// RefreshPlayerProfile pushes userID's profile to every login session they have open. Returns how many got it.
func RefreshPlayerProfile(ctx context.Context, nk *RuntimeGoNakamaModule, userID string) int {
	if nk == nil || nk.tracker == nil || nk.sessionRegistry == nil {
		return 0
	}
	uid, err := uuid.FromString(userID)
	if err != nil {
		return 0
	}
	presences := nk.tracker.ListByStream(PresenceStream{Mode: StreamModeStatus, Subject: uid}, true, true)
	if len(presences) == 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, profileRefreshTimeout)
	defer cancel()
	profile, err := EVRProfileLoad(ctx, nk, userID)
	if err != nil {
		nk.logger.Warn("Live profile refresh: profile not loaded", zap.String("uid", userID), zap.Error(err))
		return 0
	}
	sent := 0
	for _, p := range presences {
		ws, ok := nk.sessionRegistry.Get(p.ID.SessionID).(*sessionWS)
		if !ok || ws == nil {
			continue
		}
		if refreshSessionProfile(ctx, nk.logger, nk, ws, profile) {
			sent++
		}
	}
	nk.logger.Info("Live profile refresh", zap.String("uid", userID), zap.Int("sessions", len(presences)), zap.Int("sent", sent))
	return sent
}

// RefreshAllProfiles pushes the profile of every player with a login session open (an item became, or stopped being,
// owned by everyone). One player at a time, in the background of the caller.
func RefreshAllProfiles(ctx context.Context, nk *RuntimeGoNakamaModule) int {
	if nk == nil || nk.sessionRegistry == nil {
		return 0
	}
	users := map[string]bool{}
	nk.sessionRegistry.Range(func(s Session) bool {
		if ws, ok := s.(*sessionWS); ok && ws != nil {
			if params, ok := LoadParams(ws.Context()); ok && params != nil && params.profile != nil {
				users[ws.userID.String()] = true
			}
		}
		return true
	})
	sent := 0
	for u := range users {
		if ctx.Err() != nil {
			break
		}
		sent += RefreshPlayerProfile(ctx, nk, u)
	}
	return sent
}
