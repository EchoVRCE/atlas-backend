package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// inviteGuild is one guild the caller may host an invite game in.
type inviteGuild struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// inviteUserGuilds lists the guilds the caller belongs to and is not suspended in (a var for tests).
var inviteUserGuilds = defaultInviteUserGuilds

func defaultInviteUserGuilds(ctx context.Context, nk runtime.NakamaModule, userID string) ([]inviteGuild, error) {
	appBot := globalAppBot.Load()
	if appBot == nil || appBot.guildGroupRegistry == nil {
		return nil, fmt.Errorf("the Discord bot is not running")
	}
	groups, err := GuildUserGroupsList(ctx, nk, appBot.guildGroupRegistry, userID)
	if err != nil {
		return nil, err
	}
	out := make([]inviteGuild, 0, len(groups))
	for id, g := range groups {
		if g == nil || g.IsSuspended(userID, nil) {
			continue
		}
		out = append(out, inviteGuild{ID: id, Name: g.Name()})
	}
	return out, nil
}

// inviteChosenGroup is the guild an invite RPC works in: `requested` (a guild id) when given, else the caller's
// active guild (the one /set-lobby picks). Membership is checked by the caller, as for the active guild.
func inviteChosenGroup(ctx context.Context, nk runtime.NakamaModule, userID, requested string) (uuid.UUID, error) {
	if requested = strings.TrimSpace(requested); requested != "" {
		id, err := uuid.FromString(requested)
		if err != nil || id == uuid.Nil {
			return uuid.Nil, inviteRefusal("invalid")
		}
		return id, nil
	}
	id, err := inviteActiveGroup(ctx, nk, userID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("active guild: %w", err)
	}
	return id, nil
}

type inviteGuildsResponse struct {
	Active string        `json:"active"`
	Guilds []inviteGuild `json:"guilds"`
}

// InviteGuildsRPC (invite/guilds) lists the guilds the caller can host an invite game in, for the CREATE GAME
// wizard's GUILD row: the active guild first (the one /set-lobby picks; "active" is its id, "" when it is none of
// these), then the others by name. Reads only.
func InviteGuildsRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if userID == "" {
		return "", runtime.NewError("unauthenticated", StatusUnauthenticated)
	}
	guilds, err := inviteUserGuilds(ctx, nk, userID)
	if err != nil {
		return "", fmt.Errorf("invite guilds: %w", err)
	}
	active, err := inviteActiveGroup(ctx, nk, userID)
	if err != nil {
		return "", fmt.Errorf("invite guilds: active guild: %w", err)
	}
	return inviteGuildsJSON(guilds, active)
}

func inviteGuildsJSON(guilds []inviteGuild, active uuid.UUID) (string, error) {
	resp := inviteGuildsResponse{Guilds: make([]inviteGuild, 0, len(guilds))}
	others := make([]inviteGuild, 0, len(guilds))
	for _, g := range guilds {
		if active != uuid.Nil && strings.EqualFold(g.ID, active.String()) {
			resp.Active = g.ID
			resp.Guilds = append(resp.Guilds, g)
			continue
		}
		others = append(others, g)
	}
	sort.SliceStable(others, func(i, j int) bool {
		if a, b := strings.ToLower(others[i].Name), strings.ToLower(others[j].Name); a != b {
			return a < b
		}
		return others[i].ID < others[j].ID
	})
	resp.Guilds = append(resp.Guilds, others...)
	out, err := json.Marshal(resp)
	return string(out), err
}
