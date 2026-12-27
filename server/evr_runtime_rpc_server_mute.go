package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/heroiclabs/nakama-common/runtime"
)

// ServerMuteMatchPlayer is one server-muted player in mute/match's response.
type ServerMuteMatchPlayer struct {
	UserID       string `json:"user_id"`
	EvrID        string `json:"evr_id"`
	DisplayName  string `json:"display_name"`
	ExpiresAt    int64  `json:"expires_at"` // unix seconds
	AllowPrivate bool   `json:"allow_private,omitempty"`
}

// ServerMuteMatchResponse is mute/match's response.
type ServerMuteMatchResponse struct {
	MatchID string `json:"match_id,omitempty"`
	// Enforced is whether the match's game server mutes voice itself. When false the players
	// listed are muted on record only, and can still be heard.
	Enforced bool                    `json:"enforced"`
	Muted    []ServerMuteMatchPlayer `json:"muted"`
}

// ServerMuteMatchRPC (mute/match) lists the server-muted players in the caller's current match, so
// the game client can draw the red muted icon by their name (EVR-Runtime). A player is listed when
// their guild mute applies in this match (not in a private match for an allow_private mute). The
// caller in no match gets an empty list. Request: none. Errors: 16 unauthenticated.
func ServerMuteMatchRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", StatusUnauthenticated)
	}
	resp, err := serverMutesInUsersMatch(ctx, logger, nk, userID)
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return "", runtime.NewError("failed to marshal response", StatusInternalError)
	}
	return string(out), nil
}

func serverMutesInUsersMatch(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, userID string) (*ServerMuteMatchResponse, error) {
	resp := &ServerMuteMatchResponse{Muted: []ServerMuteMatchPlayer{}}
	presences, err := nk.StreamUserList(StreamModeService, userID, "", StreamLabelMatchService, false, true)
	if err != nil {
		return nil, runtime.NewError("failed to find the match", StatusInternalError)
	}
	var label *MatchLabel
	for _, p := range presences {
		if matchID := MatchIDFromStringOrNil(p.GetStatus()); !matchID.IsNil() {
			if l, err := MatchLabelByID(ctx, nk, matchID); err == nil && l != nil {
				label = l
				resp.MatchID = matchID.String()
				break
			}
		}
	}
	if label == nil {
		return resp, nil
	}
	resp.Enforced = gameServerMutesVoice(label)
	for _, p := range label.Players {
		if p.UserID == "" || p.IsReservation {
			continue
		}
		r, err := activeServerMute(ctx, nk, p.UserID, label)
		if err != nil {
			logger.Warn("Failed to read server mutes for %s: %v", p.UserID, err)
			continue
		}
		if r == nil {
			continue
		}
		resp.Muted = append(resp.Muted, ServerMuteMatchPlayer{
			UserID:       p.UserID,
			EvrID:        p.EvrID.String(),
			DisplayName:  p.DisplayName,
			ExpiresAt:    r.ExpiresAt.Unix(),
			AllowPrivate: r.AllowPrivate,
		})
	}
	return resp, nil
}
