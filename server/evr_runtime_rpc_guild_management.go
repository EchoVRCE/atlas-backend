package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/runtime"
)

type GuildGroupUpdateRequest struct {
	GroupID     string         `json:"group_id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	AvatarURL   string         `json:"avatar_url"`
	Open        *bool          `json:"open"`
	Metadata    *GroupMetadata `json:"metadata"`
}

type GuildGroupRolesUpdateRequest struct {
	GroupID string          `json:"group_id"`
	Roles   GuildGroupRoles `json:"roles"`
}

type GuildGroupTransferRequest struct {
	GroupID    string `json:"group_id"`
	NewOwnerID string `json:"new_owner_id"`
}

type GuildGroupLeaveRequest struct {
	GroupID string `json:"group_id"`
}

type GuildGroupDeleteRequest struct {
	GroupID string `json:"group_id"`
}

type DiscordGuildRolesRequest struct {
	GuildID string `json:"guild_id"`
}

type DiscordRoleInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color int    `json:"color"`
}

type DiscordGuildRolesResponse struct {
	Roles []*DiscordRoleInfo `json:"roles"`
}

// guildGroupResponse re-loads the guild group and returns it as a JSON response.
func guildGroupResponse(ctx context.Context, nk runtime.NakamaModule, groupID string) (string, error) {
	gg, err := GuildGroupLoad(ctx, nk, groupID)
	if err != nil {
		return "{}", nil // Non-fatal: the mutation succeeded, just can't return the updated state.
	}
	resp := struct {
		GuildGroup *GuildGroup `json:"guild_group"`
	}{GuildGroup: gg}
	b, err := json.Marshal(resp)
	if err != nil {
		return "{}", nil
	}
	return string(b), nil
}

// inheritanceFiltersProvided reports whether the request's metadata carries a
// suspension_inheritance_filters key at all, which the decoded struct cannot say:
// an omitted map and an explicit null decode alike.
func inheritanceFiltersProvided(payload string) bool {
	var probe struct {
		Metadata *struct {
			Filters json.RawMessage `json:"suspension_inheritance_filters"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(payload), &probe); err != nil || probe.Metadata == nil {
		return false
	}
	return probe.Metadata.Filters != nil
}

// retainedInheritanceFilters returns the stored filters whose source is still one
// of the guild's inheritance links. A filter for a source that is no longer
// linked has nothing to narrow, and carrying it would fail validation.
func retainedInheritanceFilters(stored map[string]SuspensionInheritanceFilter, linked []string) map[string]SuspensionInheritanceFilter {
	var kept map[string]SuspensionInheritanceFilter
	for src, f := range stored {
		if slices.Contains(linked, src) {
			if kept == nil {
				kept = make(map[string]SuspensionInheritanceFilter, len(stored))
			}
			kept[src] = f
		}
	}
	return kept
}

// mergedGroupMetadata lays the metadata of an update request over the stored one, field by field (the top-level keys): a
// field the request does not name keeps its stored value, a field it names is replaced whole, and null or an empty value
// clears it.
func mergedGroupMetadata(stored *GroupMetadata, payload string) (*GroupMetadata, error) {
	var request struct {
		Metadata map[string]json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return nil, err
	}
	b, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, err
	}

	// minimum_account_age_days is the old name of minimum_discord_account_age_days and stands in for it while that is 0: a
	// request that sets the new one, to 0 too, must not be overruled by a stored old one.
	if _, ok := request.Metadata["minimum_discord_account_age_days"]; ok {
		delete(fields, "minimum_account_age_days")
	}
	for name, value := range request.Metadata {
		for known := range fields {
			if strings.EqualFold(known, name) { // as encoding/json matches names
				delete(fields, known)
			}
		}
		fields[name] = value
	}

	if b, err = json.Marshal(fields); err != nil {
		return nil, err
	}
	merged := &GroupMetadata{}
	return merged, json.Unmarshal(b, merged)
}

// checkAlternateAlertChannel requires a channel to be in the guild's own Discord server: alternate account alerts name
// players' other accounts, which another server must not be told.
func checkAlternateAlertChannel(ctx context.Context, logger runtime.Logger, guildID, channelID string) error {
	if !discordSnowflakePattern.MatchString(channelID) {
		return runtime.NewError("The alt alert channel must be a Discord channel ID.", StatusInvalidArgument)
	}
	appBot := globalAppBot.Load()
	if appBot == nil || appBot.dg == nil {
		return runtime.NewError("The alt alert channel can't be checked right now. Please try again.", StatusInternalError)
	}
	channel, err := appBot.dg.Channel(channelID, discordgo.WithContext(ctx))
	if err != nil {
		var restErr *discordgo.RESTError
		if errors.As(err, &restErr) && restErr.Response != nil && (restErr.Response.StatusCode == http.StatusNotFound || restErr.Response.StatusCode == http.StatusForbidden) {
			return runtime.NewError("The bot can't see the alt alert channel. Check that it exists and that the bot has access to it.", StatusInvalidArgument)
		}
		logger.WithFields(map[string]any{"error": err, "channel_id": channelID}).Warn("Failed to load the alternate account alert channel")
		return runtime.NewError("The alt alert channel can't be checked right now. Please try again.", StatusInternalError)
	}
	if guildID == "" || channel.GuildID != guildID {
		return runtime.NewError("The alt alert channel must be in this guild's own Discord server.", StatusInvalidArgument)
	}
	return nil
}

func GuildGroupUpdateRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupUpdateRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, userID) {
		return "", runtime.NewError("permission denied: only a guild admin can update the guild", 7)
	}

	if req.Metadata != nil {
		// What the request does not name stays as it is stored: a client that was
		// shown a part of the settings must not wipe the rest by saving.
		if req.Metadata, err = mergedGroupMetadata(&gg.GroupMetadata, payload); err != nil {
			return "", runtime.NewError("invalid request payload", 3)
		}
		// So do the filters, for the sources that are still linked; sending them,
		// even empty or null, replaces them.
		if !inheritanceFiltersProvided(payload) {
			req.Metadata.SuspensionInheritanceFilters = retainedInheritanceFilters(gg.SuspensionInheritanceFilters, req.Metadata.SuspensionInheritanceGroupIDs)
		}
		if err := req.Metadata.ValidateSuspensionInheritanceFilters(); err != nil {
			return "", runtime.NewError(err.Error(), 3)
		}
		// Checked only when it changes, so that a channel deleted since does not stop the other settings from being saved.
		req.Metadata.AlternateAlertChannelID = strings.TrimSpace(req.Metadata.AlternateAlertChannelID)
		if id := req.Metadata.AlternateAlertChannelID; id != "" && id != gg.AlternateAlertChannelID {
			if err := checkAlternateAlertChannel(ctx, logger, gg.GuildID, id); err != nil {
				return "", err
			}
		}
	}

	if update := buildGroupUpdateInput(gg, &req); update != nil {
		if err := nk.GroupUpdate(ctx, req.GroupID, SystemUserID, update.Name, "", update.LangTag, update.Description, update.AvatarURL, update.Open, nil, int(gg.Group.MaxCount)); err != nil {
			return "", runtime.NewError("failed to update group", 13)
		}
	}

	if req.Metadata != nil {
		req.Metadata.GuildID = gg.GuildID
		req.Metadata.OwnerID = gg.OwnerID
		_nk, ok := nk.(*RuntimeGoNakamaModule)
		if !ok {
			return "", runtime.NewError("internal error", 13)
		}
		if err := GroupMetadataSave(ctx, _nk.db, req.GroupID, req.Metadata); err != nil {
			return "", runtime.NewError("failed to save metadata", 13)
		}
	}

	return guildGroupResponse(ctx, nk, req.GroupID)
}

func GuildGroupRolesUpdateRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupRolesUpdateRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, userID) {
		return "", runtime.NewError("permission denied: only a guild admin can update roles", 7)
	}

	gg.GroupMetadata.RoleMap = req.Roles

	_nk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok {
		return "", runtime.NewError("internal error", 13)
	}
	if err := GroupMetadataSave(ctx, _nk.db, req.GroupID, &gg.GroupMetadata); err != nil {
		return "", runtime.NewError("failed to save role map", 13)
	}

	return guildGroupResponse(ctx, nk, req.GroupID)
}

func GuildGroupTransferOwnershipRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupTransferRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" || req.NewOwnerID == "" {
		return "", runtime.NewError("group_id and new_owner_id are required", 3)
	}

	if req.NewOwnerID == userID {
		return "", runtime.NewError("cannot transfer ownership to yourself", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	oldOwnerID := gg.OwnerID

	if !gg.IsOwner(userID) {
		isGlobalOp, checkErr := isGlobalOperator(ctx, nk, userID)
		if checkErr != nil || !isGlobalOp {
			return "", runtime.NewError("permission denied: only guild owner can transfer ownership", 7)
		}
	}

	// Verify the new owner is a member of the group.
	members, _, err := nk.GroupUsersList(ctx, req.GroupID, 100, nil, "")
	if err != nil {
		return "", runtime.NewError("failed to list group members", 13)
	}
	found := false
	for _, m := range members {
		if m.User.Id == req.NewOwnerID {
			found = true
			break
		}
	}
	if !found {
		return "", runtime.NewError("new owner must be a member of the group", 3)
	}

	// Promote the new owner to superadmin (state 0). Each call promotes by one
	// level (member→admin→superadmin), so we may need up to two calls.
	for i := 0; i < 2; i++ {
		if err := nk.GroupUsersPromote(ctx, SystemUserID, req.GroupID, []string{req.NewOwnerID}); err != nil {
			return "", runtime.NewError("failed to promote new owner", 13)
		}
	}

	// Demote the old owner from superadmin to admin.
	if oldOwnerID != "" && oldOwnerID != req.NewOwnerID {
		if err := nk.GroupUsersDemote(ctx, SystemUserID, req.GroupID, []string{oldOwnerID}); err != nil {
			logger.WithFields(map[string]interface{}{"old_owner_id": oldOwnerID, "group_id": req.GroupID, "error": err}).Warn("Failed to demote old owner in group")
		}
	}

	// Update the owner in metadata.
	gg.GroupMetadata.OwnerID = req.NewOwnerID
	_nk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok {
		return "", runtime.NewError("internal error", 13)
	}
	if err := GroupMetadataSave(ctx, _nk.db, req.GroupID, &gg.GroupMetadata); err != nil {
		return "", runtime.NewError("failed to update owner in metadata", 13)
	}

	return guildGroupResponse(ctx, nk, req.GroupID)
}

func GuildGroupLeaveRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupLeaveRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if gg.IsOwner(userID) {
		return "", runtime.NewError("guild owner cannot leave; transfer ownership first", 9)
	}

	account, err := nk.AccountGetId(ctx, userID)
	if err != nil {
		return "", runtime.NewError("failed to get account", 13)
	}

	if err := nk.GroupUserLeave(ctx, req.GroupID, userID, account.User.Username); err != nil {
		return "", runtime.NewError("failed to leave group", 13)
	}

	return "{}", nil
}

func GuildGroupDeleteRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupDeleteRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !gg.IsOwner(userID) {
		isGlobalOp, checkErr := isGlobalOperator(ctx, nk, userID)
		if checkErr != nil || !isGlobalOp {
			return "", runtime.NewError("permission denied: only guild owner can delete the guild", 7)
		}
	}

	if err := nk.GroupDelete(ctx, req.GroupID); err != nil {
		return "", runtime.NewError("failed to delete group", 13)
	}

	return "{}", nil
}

func (h *RPCHandler) GuildDiscordRolesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req DiscordGuildRolesRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GuildID == "" {
		return "", runtime.NewError("guild_id is required", 3)
	}

	groupID := h.GuildIDToGroupID(req.GuildID)
	if groupID == "" {
		return "", runtime.NewError("guild not found", 5)
	}

	gg, err := GuildGroupLoad(ctx, nk, groupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, userID) {
		return "", runtime.NewError("permission denied: only a guild admin can fetch discord roles", 7)
	}

	if h.dg == nil {
		return "", runtime.NewError("discord session unavailable", 13)
	}

	dgRoles, err := h.dg.GuildRoles(req.GuildID)
	if err != nil {
		return "", runtime.NewError("failed to fetch discord roles", 13)
	}

	roles := make([]*DiscordRoleInfo, 0, len(dgRoles))
	for _, r := range dgRoles {
		roles = append(roles, &DiscordRoleInfo{
			ID:    r.ID,
			Name:  r.Name,
			Color: r.Color,
		})
	}

	resp := DiscordGuildRolesResponse{Roles: roles}
	b, err := json.Marshal(resp)
	if err != nil {
		return "", runtime.NewError("failed to marshal response", 13)
	}
	return string(b), nil
}

func isGlobalOperator(ctx context.Context, nk runtime.NakamaModule, userID string) (bool, error) {
	groups, _, err := nk.UserGroupsList(ctx, userID, 100, nil, "")
	if err != nil {
		return false, err
	}
	for _, ug := range groups {
		if ug.Group.Name == GroupGlobalOperators {
			return true, nil
		}
	}
	return false, nil
}

type groupUpdateInput struct {
	Name        string
	LangTag     string
	Description string
	AvatarURL   string
	Open        bool
}

func buildGroupUpdateInput(gg *GuildGroup, req *GuildGroupUpdateRequest) *groupUpdateInput {
	if gg == nil || gg.Group == nil || req == nil {
		return nil
	}

	// Only pass fields that are explicitly provided in the request.
	// GroupUpdate treats empty strings as "field not updated", so we leave
	// unchanged fields empty to avoid overwriting concurrent modifications.
	input := &groupUpdateInput{
		Open: gg.Group.Open.GetValue(),
	}

	changed := false
	if req.Name != "" {
		input.Name = req.Name
		changed = true
	}
	if req.Description != "" {
		input.Description = req.Description
		changed = true
	}
	if req.AvatarURL != "" {
		input.AvatarURL = req.AvatarURL
		changed = true
	}
	if req.Open != nil {
		input.Open = *req.Open
		changed = true
	}

	if !changed {
		return nil
	}
	return input
}
