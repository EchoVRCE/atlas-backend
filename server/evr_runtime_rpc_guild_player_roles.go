package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// GuildPlayerRolesRequest names one player by account ID or by Discord ID. With neither it is the caller.
type GuildPlayerRolesRequest struct {
	UserID    string `json:"user_id"`
	DiscordID string `json:"discord_id"`
}

// GuildPlayerRoles is one guild a player is in, and the roles the player holds there.
type GuildPlayerRoles struct {
	GroupID string   `json:"group_id"`
	GuildID string   `json:"guild_id"` // The Discord server's ID, as match/prepare takes it.
	Name    string   `json:"name"`
	Roles   []string `json:"roles"` // owner, moderator, auditor, server_host, allocator, member
}

type GuildPlayerRolesResponse struct {
	Guilds []GuildPlayerRoles `json:"guilds"`
}

// GuildPlayerRolesRPC answers which guilds one player is in and which roles they hold there, for tools that give
// their users access by it. guildgroup's role_cache tells the same, but of every member at once.
//
// Players get all of their own guilds, and global operators get all of anybody's. Anybody else gets only the guilds
// where they are staff themselves (canReadGuildRoles), so one guild's staff learns nothing about another guild. A
// player who is unknown, or in none of those guilds, has the same empty list. Whether a player is suspended is never
// part of the answer.
func GuildPlayerRolesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	callerID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || callerID == "" {
		return "", runtime.NewError("authentication required", StatusUnauthenticated)
	}

	request := GuildPlayerRolesRequest{}
	if payload != "" {
		if err := json.Unmarshal([]byte(payload), &request); err != nil {
			return "", runtime.NewError("invalid request payload", StatusInvalidArgument)
		}
	}

	targetID, known := callerID, true
	switch {
	case request.UserID != "" && request.DiscordID != "":
		return "", runtime.NewError("give user_id or discord_id, not both", StatusInvalidArgument)
	case request.UserID != "":
		id, err := uuid.FromString(request.UserID)
		if err != nil || id.IsNil() {
			return "", runtime.NewError("invalid user_id", StatusInvalidArgument)
		}
		targetID = id.String()
	case request.DiscordID != "":
		id, err := GetUserIDByDiscordID(ctx, db, request.DiscordID)
		if errors.Is(err, ErrAccountNotFound) {
			targetID, known = "", false
		} else if err != nil {
			logger.WithField("error", err).Error("Failed to find the player")
			return "", runtime.NewError("failed to find the player", StatusInternalError)
		} else {
			targetID = id
		}
	}

	readsAll := targetID == callerID
	if !readsAll {
		isOperator, err := callerIsGlobalOperator(ctx, db, callerID)
		if err != nil {
			return "", runtime.NewError("failed to check operator permissions", StatusInternalError)
		}
		readsAll = isOperator
	}

	var staffOf map[string]*GuildGroup
	if !readsAll {
		callerGuilds, err := GuildUserGroupsList(ctx, nk, nil, callerID)
		if err != nil {
			logger.WithField("error", err).Error("Failed to load the caller's guilds")
			return "", runtime.NewError("failed to load guilds", StatusInternalError)
		}
		staffOf = make(map[string]*GuildGroup, len(callerGuilds))
		for groupID, gg := range callerGuilds {
			if canReadGuildRoles(gg, callerID) {
				staffOf[groupID] = gg
			}
		}
		if len(staffOf) == 0 {
			return "", runtime.NewError("you must be on the staff of a guild, or a global operator", StatusPermissionDenied)
		}
	}

	response := GuildPlayerRolesResponse{Guilds: make([]GuildPlayerRoles, 0)}
	if known {
		guilds, err := GuildUserGroupsList(ctx, nk, nil, targetID)
		if err != nil {
			logger.WithField("error", err).Error("Failed to load the player's guilds")
			return "", runtime.NewError("failed to load guilds", StatusInternalError)
		}
		for groupID, gg := range guilds {
			if _, ok := staffOf[groupID]; !readsAll && !ok {
				continue
			}
			response.Guilds = append(response.Guilds, GuildPlayerRoles{
				GroupID: groupID,
				GuildID: gg.GuildID,
				Name:    gg.Name(),
				Roles:   guildRoleNames(gg, targetID),
			})
		}
	}
	sort.Slice(response.Guilds, func(i, j int) bool {
		a, b := response.Guilds[i], response.Guilds[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.GroupID < b.GroupID
	})

	data, err := json.Marshal(response)
	if err != nil {
		return "", runtime.NewError("failed to marshal response", StatusInternalError)
	}
	return string(data), nil
}

// canReadGuildRoles reports whether userID may see which roles the guild's other members hold: its owner,
// moderators, auditors and allocators, and whoever the guild gave its API access role.
func canReadGuildRoles(gg *GuildGroup, userID string) bool {
	return gg.IsOwner(userID) || gg.IsEnforcer(userID) || gg.IsAuditor(userID) || gg.IsAllocator(userID) || gg.IsAPIAccess(userID)
}

// guildRoleNames lists the roles userID holds in the guild, by the names the guild's role map uses.
func guildRoleNames(gg *GuildGroup, userID string) []string {
	names := make([]string, 0, 6)
	for _, role := range []struct {
		name string
		held bool
	}{
		{"owner", gg.IsOwner(userID)},
		{"moderator", gg.IsEnforcer(userID)},
		{"auditor", gg.IsAuditor(userID)},
		{"server_host", gg.IsServerHost(userID)},
		{"allocator", gg.IsAllocator(userID)},
		{"member", gg.IsMember(userID)},
	} {
		if role.held {
			names = append(names, role.name)
		}
	}
	return names
}

func callerIsGlobalOperator(ctx context.Context, db *sql.DB, userID string) (bool, error) {
	if perms := PermissionsFromContext(ctx); perms != nil {
		return perms.IsGlobalOperator, nil
	}
	return CheckSystemGroupMembership(ctx, db, userID, GroupGlobalOperators)
}
