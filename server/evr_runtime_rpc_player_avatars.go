package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// playerAvatarsMaxIDs is the most players one player/avatars request may name.
const playerAvatarsMaxIDs = 100

type PlayerAvatarsRequest struct {
	UserIDs []string `json:"user_ids"`
}

// PlayerAvatar is one player's picture. The picture's link holds the player's Discord ID.
type PlayerAvatar struct {
	UserID    string `json:"user_id"`
	AvatarURL string `json:"avatar_url"`
	DiscordID string `json:"discord_id"`
}

type PlayerAvatarsResponse struct {
	Players []PlayerAvatar `json:"players"`
}

// PlayerAvatarsRPC gives the pictures and Discord IDs of up to 100 players, for the web portal's moderator pages.
//
// Global operators get every player they name. A guild's owner and moderators get the ones who are in that guild,
// whose Discord accounts they see there already: anybody can own a guild, so being a moderator somewhere is no
// reason to be told every player's Discord ID. Anybody else is refused. A named player who is not in the answer is
// either unknown or not the caller's to see; the answer does not say which.
func PlayerAvatarsRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	callerID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || callerID == "" {
		return "", runtime.NewError("authentication required", StatusUnauthenticated)
	}

	request := PlayerAvatarsRequest{}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("invalid request payload", StatusInvalidArgument)
	}
	if len(request.UserIDs) == 0 {
		return "", runtime.NewError("user_ids is required", StatusInvalidArgument)
	}
	if len(request.UserIDs) > playerAvatarsMaxIDs {
		return "", runtime.NewError(fmt.Sprintf("at most %d user_ids", playerAvatarsMaxIDs), StatusInvalidArgument)
	}
	for _, id := range request.UserIDs {
		// Only the plain form: the parser takes others, which the database does not.
		if parsed := uuid.FromStringOrNil(id); parsed.IsNil() || !strings.EqualFold(parsed.String(), id) {
			return "", runtime.NewError("invalid user ID in user_ids", StatusInvalidArgument)
		}
	}

	isOperator, err := callerIsGlobalOperator(ctx, db, callerID)
	if err != nil {
		return "", runtime.NewError("failed to check operator permissions", StatusInternalError)
	}
	moderated := make([]string, 0)
	if !isOperator {
		guilds, err := GuildUserGroupsList(ctx, nk, nil, callerID)
		if err != nil {
			logger.WithField("error", err).Error("Failed to load the caller's guilds")
			return "", runtime.NewError("failed to load guilds", StatusInternalError)
		}
		for groupID, gg := range guilds {
			if gg.IsOwner(callerID) || gg.IsEnforcer(callerID) {
				moderated = append(moderated, groupID)
			}
		}
		if len(moderated) == 0 {
			return "", runtime.NewError("you must be a guild moderator or global operator", StatusPermissionDenied)
		}
	}

	players, err := playerAvatars(ctx, db, request.UserIDs, isOperator, moderated)
	if err != nil {
		logger.WithField("error", err).Error("Failed to read avatars")
		return "", runtime.NewError("failed to read avatars", StatusInternalError)
	}

	data, err := json.Marshal(PlayerAvatarsResponse{Players: players})
	if err != nil {
		return "", runtime.NewError("failed to marshal response", StatusInternalError)
	}
	return string(data), nil
}

// playerAvatars reads the named players' avatars: all of them, or only those who are in one of the groups.
func playerAvatars(ctx context.Context, db *sql.DB, userIDs []string, all bool, groupIDs []string) ([]PlayerAvatar, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT u.id, COALESCE(u.avatar_url, ''), COALESCE(u.custom_id, '')
		FROM users u
		WHERE u.id = ANY($1::UUID[])
		  AND ($2::BOOLEAN OR EXISTS (
			SELECT 1 FROM group_edge e
			WHERE e.source_id = u.id AND e.destination_id = ANY($3::UUID[]) AND e.state >= 0 AND e.state <= 2))
		ORDER BY u.id`, userIDs, all, groupIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to query avatars: %w", err)
	}
	defer rows.Close()

	players := make([]PlayerAvatar, 0, len(userIDs))
	for rows.Next() {
		var p PlayerAvatar
		if err := rows.Scan(&p.UserID, &p.AvatarURL, &p.DiscordID); err != nil {
			return nil, fmt.Errorf("failed to scan avatar: %w", err)
		}
		players = append(players, p)
	}
	return players, rows.Err()
}
