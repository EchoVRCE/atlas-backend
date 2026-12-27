package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/internal/intents"
	"github.com/heroiclabs/nakama/v3/server/socialauth"
)

// sessionVarMemberships is the session var only account/authenticate/password sets: the account's role bits in each of
// its guilds (guildGroupPermissions).
const sessionVarMemberships = "memberships"

// refreshedSessionVars returns the vars of a refreshed session. They hold the account's rights, so they are computed
// again from the database, by the function of the sign-in that made the old token: a right the account has lost is gone
// at its next refresh. Of the old token's vars only two things are used: which sign-in that was, and which intents were
// requested there.
//
// The tokens the game holds (/evr/runtime/token, device/auth/*: mintDeviceAuthTokenPair) never come here. They are
// signed with the session key, not the refresh key, and are refreshed by device/auth/refresh.
func refreshedSessionVars(ctx context.Context, db *sql.DB, nk runtime.NakamaModule, userID string, old map[string]string) (map[string]string, error) {
	if _, ok := old[sessionVarMemberships]; !ok {
		return socialauth.SetUpSessionVars(ctx, db, userID)
	}
	requested := intents.SessionVars{}
	if err := requested.UnmarshalVars(old); err != nil {
		return nil, err
	}
	return passwordSessionVars(ctx, db, nk, userID, requested.Intents)
}

// passwordSessionVars returns the vars of an account/authenticate/password session: the requested intents, if the
// account is a global developer, and its role bits in each of its guilds.
func passwordSessionVars(ctx context.Context, db *sql.DB, nk runtime.NakamaModule, userID string, requested intents.Intent) (map[string]string, error) {
	sessionVars := intents.SessionVars{}
	if requested != (intents.Intent{}) {
		isGlobalDeveloper, err := CheckGroupMembershipByName(ctx, db, userID, GroupGlobalDevelopers, "system")
		if err != nil {
			return nil, err
		}
		if isGlobalDeveloper {
			sessionVars.Intents = requested
		}
	}
	vars := sessionVars.MarshalVars()

	guildGroups, err := GuildUserGroupsList(ctx, nk, nil, userID)
	if err != nil {
		return nil, err
	}
	memberships := make(map[string]uint64, len(guildGroups))
	for id, gg := range guildGroups {
		memberships[id] = gg.MembershipBitSet(userID)
	}
	data, err := json.Marshal(memberships)
	if err != nil {
		return nil, err
	}
	vars[sessionVarMemberships] = string(data)
	return vars, nil
}
