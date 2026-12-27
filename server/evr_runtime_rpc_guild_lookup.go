package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/heroiclabs/nakama-common/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GuildGroupLookupRPCRequest struct {
	DiscordGuildID string `json:"discord_guild_id"`
}

type GuildGroupLookupRPCResponse struct {
	GroupID        string `json:"group_id"`
	Name           string `json:"name"`
	AvatarURL      string `json:"avatar_url"`
	DiscordGuildID string `json:"discord_guild_id"`
}

// GuildGroupLookupRPC finds the guild group of a Discord server, for a page of the web portal that was given the
// server's ID. Any session may ask: the answer is a small part of what guildgroup gives any session.
func GuildGroupLookupRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	if userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string); !ok || userID == "" {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	request := GuildGroupLookupRPCRequest{}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("Error unmarshalling request: "+err.Error(), StatusInvalidArgument)
	}
	if request.DiscordGuildID == "" {
		return "", runtime.NewError("discord_guild_id is required", StatusInvalidArgument)
	}

	groupID, err := GetGroupIDByGuildID(ctx, db, request.DiscordGuildID)
	if status.Code(err) == codes.NotFound {
		return "", runtime.NewError("no guild is linked to that Discord server", StatusNotFound)
	} else if err != nil {
		logger.WithField("error", err).Error("Failed to look up guild group")
		return "", runtime.NewError("Failed to look up guild group", StatusInternalError)
	}
	groups, err := nk.GroupsGetId(ctx, []string{groupID})
	if err != nil || len(groups) != 1 {
		logger.WithField("error", err).Error("Failed to load guild group")
		return "", runtime.NewError("Failed to load guild group", StatusInternalError)
	}

	data, err := json.Marshal(GuildGroupLookupRPCResponse{
		GroupID:        groupID,
		Name:           groups[0].GetName(),
		AvatarURL:      groups[0].GetAvatarUrl(),
		DiscordGuildID: request.DiscordGuildID,
	})
	if err != nil {
		return "", runtime.NewError("Failed to marshal response", StatusInternalError)
	}
	return string(data), nil
}
