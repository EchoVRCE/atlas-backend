package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

type PlayerDefaultGuildRPCRequest struct {
	GuildID string `json:"guild_id"` // The guild's group ID; empty for none
}

type PlayerDefaultGuildRPCResponse struct {
	GuildID string `json:"guild_id"`
}

// PlayerDefaultGuildRPC sets the caller's own default guild, one they are in: /set-lobby for a client that holds a
// session. An empty guild_id clears it, and the next login picks one, as it does for a player who has left theirs.
func PlayerDefaultGuildRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	request := PlayerDefaultGuildRPCRequest{}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("Error unmarshalling request: "+err.Error(), StatusInvalidArgument)
	}

	if request.GuildID != "" {
		guildGroups, err := GuildUserGroupsList(ctx, nk, nil, userID)
		if err != nil {
			logger.WithField("error", err).Error("Failed to load guild groups")
			return "", runtime.NewError("Failed to load your guilds", StatusInternalError)
		}
		if _, ok := guildGroups[request.GuildID]; !ok {
			return "", runtime.NewError("You are not a member of that guild", StatusPermissionDenied)
		}
	}

	profile, err := EVRProfileLoad(ctx, nk, userID)
	if err != nil {
		logger.WithField("error", err).Error("Failed to load profile")
		return "", runtime.NewError("Failed to load your profile", StatusInternalError)
	}
	profile.SetActiveGroupID(uuid.FromStringOrNil(request.GuildID))
	if err := EVRProfileUpdate(ctx, nk, userID, profile); err != nil {
		logger.WithField("error", err).Error("Failed to save default guild")
		return "", runtime.NewError("Failed to save the default guild. Try again.", StatusInternalError)
	}

	data, err := json.Marshal(PlayerDefaultGuildRPCResponse{GuildID: request.GuildID})
	if err != nil {
		return "", runtime.NewError("Failed to marshal response", StatusInternalError)
	}
	return string(data), nil
}
