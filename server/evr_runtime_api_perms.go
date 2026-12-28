package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/internal/intents"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// AfterReadStorageObjectsHook is a hook that runs after reading storage objects.
// It checks if the intent includes storage objects access and retries the request as the system user if any objects are missing from the response.
func AfterReadStorageObjectsHook(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, out *api.StorageObjects, in *api.ReadStorageObjectsRequest) error {
	if out == nil || in == nil {
		return nil
	}

	vars, err := intents.SessionVarsFromRuntimeContext(ctx)
	if err != nil {
		logger.Error("Failed to parse session variables from context", zap.Error(err))
		return err
	}

	type objCompact struct {
		Collection string
		Key        string
		UserID     string
	}
	isAuthoritative := false

	if vars != nil && (vars.Intents.StorageObjects || vars.Intents.IsGlobalOperator) {
		isAuthoritative = true
	}

	if isAuthoritative {
		// If the returned value was empty, retry the request as the system user.
		returnedMap := make(map[objCompact]struct{})
		for _, obj := range out.Objects {
			returnedMap[objCompact{
				Collection: obj.Collection,
				Key:        obj.Key,
				UserID:     obj.UserId,
			}] = struct{}{}
		}

		// Find any missing objects in the response.
		ops := make([]*runtime.StorageRead, 0)
		for _, obj := range in.ObjectIds {
			if _, exists := returnedMap[objCompact{
				Collection: obj.Collection,
				Key:        obj.Key,
				UserID:     obj.UserId,
			}]; !exists {
				ops = append(ops, &runtime.StorageRead{
					Collection: obj.Collection,
					Key:        obj.Key,
					UserID:     obj.UserId,
				})
			}
		}
		if len(ops) > 0 {
			// retry as the system user
			objs, err := nk.StorageRead(ctx, ops)
			if err != nil {
				logger.Error("Failed to read storage objects as system user", zap.Error(err))
				return err
			}
			for _, obj := range objs {
				out.Objects = append(out.Objects, &api.StorageObject{
					Collection:      obj.Collection,
					Key:             obj.Key,
					UserId:          obj.UserId,
					Value:           obj.Value,
					Version:         obj.Version,
					PermissionRead:  obj.PermissionRead,
					PermissionWrite: obj.PermissionWrite,
				})
			}
		}
	}

	return nil
}

// checkStorageObjectAuthorization checks if the context has authorization to access storage objects.
// Returns true if authorized (has StorageObjects or IsGlobalOperator intent), false otherwise.

func checkStorageObjectAuthorization(ctx context.Context, logger runtime.Logger) (bool, error) {
	vars, err := intents.SessionVarsFromRuntimeContext(ctx)
	if err != nil {
		logger.Error("Failed to parse session variables from context", zap.Error(err))
		return false, err
	}

	if vars != nil && (vars.Intents.StorageObjects || vars.Intents.IsGlobalOperator || vars.Intents.IsGlobalDeveloper || vars.Intents.IsGlobalBot) {
		return true, nil
	}

	// Missing the required intent is a normal "not authorized" result, not an
	// error: the Before* hooks block such requests by returning (nil, nil). The
	// error return is reserved for genuine failures (e.g. unparsable vars above).
	return false, nil
}

// BeforeWriteStorageObjectsHook is a hook that runs before writing storage objects.
// It checks if the intent includes storage objects access and blocks the request if not authorized.
// It also validates that matchmaking config writes include a version to prevent overwriting with stale data.
func BeforeWriteStorageObjectsHook(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, in *api.WriteStorageObjectsRequest) (*api.WriteStorageObjectsRequest, error) {
	if in == nil {
		return nil, nil
	}

	isAuthorized, err := checkStorageObjectAuthorization(ctx, logger)
	if err != nil {
		return nil, err
	}

	if !isAuthorized {
		// Block the request by returning nil
		return nil, nil
	}

	// Validate matchmaking config writes require a version field
	for _, obj := range in.Objects {
		if obj.Collection == MatchmakerStorageCollection && obj.Key == MatchmakingConfigStorageKey {
			if obj.Version == "" {
				logger.WithFields(map[string]interface{}{
					"collection": obj.Collection,
					"key":        obj.Key,
				}).Warn("Matchmaking config write rejected: version is required to prevent overwriting with stale data")
				return nil, runtime.NewError("Matchmaking config write requires a version. Read the current object first and include the version to prevent overwriting with stale data.", StatusFailedPrecondition)
			}
		}
	}

	return in, nil
}

// BeforeDeleteStorageObjectsHook is a hook that runs before deleting storage objects.
// It checks if the intent includes storage objects access and blocks the request if not authorized.
func BeforeDeleteStorageObjectsHook(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, in *api.DeleteStorageObjectsRequest) (*api.DeleteStorageObjectsRequest, error) {
	if in == nil {
		return nil, nil
	}

	isAuthorized, err := checkStorageObjectAuthorization(ctx, logger)
	if err != nil {
		return nil, err
	}

	if !isAuthorized {
		// Block the request by returning nil
		return nil, nil
	}

	return in, nil
}

// BeforeListMatchesHook refuses a listing that searches on an address, a place or
// a login's id (privateMatchFields) unless the caller has Global Private Data
// Access. It changes nothing in the request; what each caller sees of the matches
// found is AfterListMatchesHook's.
func BeforeListMatchesHook(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, in *api.ListMatchesRequest) (*api.ListMatchesRequest, error) {
	refusal := checkMatchQuery(in.GetQuery().GetValue())
	if refusal == nil && in.GetLabel().GetValue() != "" {
		refusal = errPrivateMatchField("label") // It is compared with the whole label.
	}
	if refusal == nil {
		return in, nil
	}

	if userID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string); userID != "" {
		privileged, err := callerHasPrivateDataAccess(ctx, db, userID)
		if err != nil {
			return nil, runtime.NewError("failed to check private data access", StatusInternalError)
		}
		if privileged {
			return in, nil
		}
	}
	return nil, refusal
}

// registerMatchListHooks puts the two hooks around the match listing.
func registerMatchListHooks(initializer runtime.Initializer) error {
	if err := initializer.RegisterBeforeListMatches(BeforeListMatchesHook); err != nil {
		return fmt.Errorf("unable to register BeforeListMatches hook: %w", err)
	}
	if err := initializer.RegisterAfterListMatches(AfterListMatchesHook); err != nil {
		return fmt.Errorf("unable to register AfterListMatches hook: %w", err)
	}
	return nil
}

// RestrictAPIFunctionAccess denies client access to an upstream endpoint by
// registering a before-hook that returns an empty request. name identifies the
// endpoint in the returned error -- the call site passes a bare method value,
// which carries no name of its own, and "RestrictAPIFunctionAccess failed" does
// not tell an operator which endpoint was left open.
//
// A non-nil error means the endpoint is NOT restricted. It is never advisory.
//
// The name is a literal, so it can drift from the method it labels and nothing
// mechanical would catch it -- an operator would then be told the wrong endpoint
// was left open. No drift has been observed, so this is a note rather than a
// test: one anecdote is not a pattern. If it happens twice, mint the check. The
// check itself is one line, and it currently reports zero mismatches across all
// 53 entries:
//
//	grep -oE 'RestrictAPIFunctionAccess\("([A-Za-z]+)", initializer\.([A-Za-z]+)\)' \
//	  server/evr_runtime_api_perms.go \
//	  | sed -E 's/.*\("([A-Za-z]+)", initializer\.([A-Za-z]+)\)/\1 \2/' \
//	  | awk '$1!=$2'
func RestrictAPIFunctionAccess[T any](name string, beforeFn func(fn func(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, in T) (T, error)) error) error {

	noopFn := func(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, in T) (v T, err error) {
		return v, nil
	}

	if err := beforeFn(noopFn); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func registerAPIGuards(initializer runtime.Initializer) error {
	rtMessages := []string{
		"ChannelJoin",
		"ChannelLeave",
		"ChannelMessageRemove",
		"ChannelMessageSend",
		"ChannelMessageUpdate",
		"MatchCreate",
		"MatchDataSend",
		"MatchJoin",
		"MatchLeave",
		"MatchmakerAdd",
		"MatchmakerRemove",
		"PartyAccept",
		"PartyClose",
		"PartyCreate",
		"PartyDataSend",
		"PartyJoin",
		"PartyJoinRequestList",
		"PartyLeave",
		"PartyMatchmakerAdd",
		"PartyMatchmakerRemove",
		"PartyPromote",
		"PartyRemove",
		"StatusFollow",
		"StatusUnfollow",
		"StatusUpdate",
		//"Ping",
		//"Pong",
		//"Rpc",
	}

	// Each entry below DENIES client access to an upstream Nakama endpoint. A
	// registration that fails leaves that endpoint reachable, so the results are
	// collected instead of discarded: one failure must not hide the others, and
	// each error names the endpoint it belongs to.
	//
	// The commented-out entries are a deliberate record of what is NOT
	// restricted. Do not delete them and do not enable them here.
	registrations := []error{
		RestrictAPIFunctionAccess("RegisterBeforeAddGroupUsers", initializer.RegisterBeforeAddGroupUsers),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateApple", initializer.RegisterBeforeAuthenticateApple),
		//RestrictAPIFunctionAccess("RegisterBeforeAuthenticateCustom", initializer.RegisterBeforeAuthenticateCustom),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateDevice", initializer.RegisterBeforeAuthenticateDevice),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateEmail", initializer.RegisterBeforeAuthenticateEmail),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateFacebook", initializer.RegisterBeforeAuthenticateFacebook),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateFacebookInstantGame", initializer.RegisterBeforeAuthenticateFacebookInstantGame),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateGameCenter", initializer.RegisterBeforeAuthenticateGameCenter),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateGoogle", initializer.RegisterBeforeAuthenticateGoogle),
		RestrictAPIFunctionAccess("RegisterBeforeAuthenticateSteam", initializer.RegisterBeforeAuthenticateSteam),
		RestrictAPIFunctionAccess("RegisterBeforeBanGroupUsers", initializer.RegisterBeforeBanGroupUsers),
		//RestrictAPIFunctionAccess("RegisterBeforeBlockFriends", initializer.RegisterBeforeBlockFriends),
		RestrictAPIFunctionAccess("RegisterBeforeCreateGroup", initializer.RegisterBeforeCreateGroup),
		//RestrictAPIFunctionAccess("RegisterBeforeDeleteFriends", initializer.RegisterBeforeDeleteFriends),
		RestrictAPIFunctionAccess("RegisterBeforeDeleteGroup", initializer.RegisterBeforeDeleteGroup),
		RestrictAPIFunctionAccess("RegisterBeforeDeleteLeaderboardRecord", initializer.RegisterBeforeDeleteLeaderboardRecord),
		RestrictAPIFunctionAccess("RegisterBeforeDeleteStorageObjects", initializer.RegisterBeforeDeleteStorageObjects),
		RestrictAPIFunctionAccess("RegisterBeforeDeleteTournamentRecord", initializer.RegisterBeforeDeleteTournamentRecord),
		RestrictAPIFunctionAccess("RegisterBeforeDemoteGroupUsers", initializer.RegisterBeforeDemoteGroupUsers),
		RestrictAPIFunctionAccess("RegisterBeforeGetSubscription", initializer.RegisterBeforeGetSubscription),
		//RestrictAPIFunctionAccess("RegisterBeforeGetUsers", initializer.RegisterBeforeGetUsers),
		RestrictAPIFunctionAccess("RegisterBeforeImportFacebookFriends", initializer.RegisterBeforeImportFacebookFriends),
		RestrictAPIFunctionAccess("RegisterBeforeImportSteamFriends", initializer.RegisterBeforeImportSteamFriends),
		RestrictAPIFunctionAccess("RegisterBeforeJoinGroup", initializer.RegisterBeforeJoinGroup),
		RestrictAPIFunctionAccess("RegisterBeforeJoinTournament", initializer.RegisterBeforeJoinTournament),
		RestrictAPIFunctionAccess("RegisterBeforeKickGroupUsers", initializer.RegisterBeforeKickGroupUsers),
		RestrictAPIFunctionAccess("RegisterBeforeLeaveGroup", initializer.RegisterBeforeLeaveGroup),
		RestrictAPIFunctionAccess("RegisterBeforeLinkApple", initializer.RegisterBeforeLinkApple),
		RestrictAPIFunctionAccess("RegisterBeforeLinkCustom", initializer.RegisterBeforeLinkCustom),
		RestrictAPIFunctionAccess("RegisterBeforeLinkDevice", initializer.RegisterBeforeLinkDevice),
		RestrictAPIFunctionAccess("RegisterBeforeLinkEmail", initializer.RegisterBeforeLinkEmail),
		RestrictAPIFunctionAccess("RegisterBeforeLinkFacebook", initializer.RegisterBeforeLinkFacebook),
		RestrictAPIFunctionAccess("RegisterBeforeLinkFacebookInstantGame", initializer.RegisterBeforeLinkFacebookInstantGame),
		RestrictAPIFunctionAccess("RegisterBeforeLinkGameCenter", initializer.RegisterBeforeLinkGameCenter),
		RestrictAPIFunctionAccess("RegisterBeforeLinkGoogle", initializer.RegisterBeforeLinkGoogle),
		RestrictAPIFunctionAccess("RegisterBeforeLinkSteam", initializer.RegisterBeforeLinkSteam),
		//RestrictAPIFunctionAccess("RegisterBeforeListChannelMessages", initializer.RegisterBeforeListChannelMessages),
		//RestrictAPIFunctionAccess("RegisterBeforeListFriends", initializer.RegisterBeforeListFriends),
		//RestrictAPIFunctionAccess("RegisterBeforeListGroups", initializer.RegisterBeforeListGroups),
		//RestrictAPIFunctionAccess("RegisterBeforeListGroupUsers", initializer.RegisterBeforeListGroupUsers),
		//RestrictAPIFunctionAccess("RegisterBeforeListLeaderboardRecords", initializer.RegisterBeforeListLeaderboardRecords),
		//RestrictAPIFunctionAccess("RegisterBeforeListLeaderboardRecordsAroundOwner", initializer.RegisterBeforeListLeaderboardRecordsAroundOwner),
		//RestrictAPIFunctionAccess("RegisterBeforeListMatches", initializer.RegisterBeforeListMatches),
		//RestrictAPIFunctionAccess("RegisterBeforeDeleteNotifications", initializer.RegisterBeforeDeleteNotifications),
		//RestrictAPIFunctionAccess("RegisterBeforeListNotifications", initializer.RegisterBeforeListNotifications),
		//RestrictAPIFunctionAccess("RegisterBeforeListStorageObjects", initializer.RegisterBeforeListStorageObjects),
		//RestrictAPIFunctionAccess("RegisterBeforeListSubscriptions", initializer.RegisterBeforeListSubscriptions),
		RestrictAPIFunctionAccess("RegisterBeforeListTournamentRecords", initializer.RegisterBeforeListTournamentRecords),
		//RestrictAPIFunctionAccess("RegisterBeforeListTournamentRecordsAroundOwner", initializer.RegisterBeforeListTournamentRecordsAroundOwner),
		//RestrictAPIFunctionAccess("RegisterBeforeListTournaments", initializer.RegisterBeforeListTournaments),
		//RestrictAPIFunctionAccess("RegisterBeforeListUserGroups", initializer.RegisterBeforeListUserGroups),
		RestrictAPIFunctionAccess("RegisterBeforePromoteGroupUsers", initializer.RegisterBeforePromoteGroupUsers),
		//RestrictAPIFunctionAccess("RegisterBeforeReadStorageObjects", initializer.RegisterBeforeReadStorageObjects),
		//RestrictAPIFunctionAccess("RegisterBeforeSessionLogout", initializer.RegisterBeforeSessionLogout),
		//RestrictAPIFunctionAccess("RegisterBeforeSessionRefresh", initializer.RegisterBeforeSessionRefresh),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkApple", initializer.RegisterBeforeUnlinkApple),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkCustom", initializer.RegisterBeforeUnlinkCustom),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkDevice", initializer.RegisterBeforeUnlinkDevice),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkEmail", initializer.RegisterBeforeUnlinkEmail),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkFacebook", initializer.RegisterBeforeUnlinkFacebook),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkFacebookInstantGame", initializer.RegisterBeforeUnlinkFacebookInstantGame),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkGameCenter", initializer.RegisterBeforeUnlinkGameCenter),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkGoogle", initializer.RegisterBeforeUnlinkGoogle),
		RestrictAPIFunctionAccess("RegisterBeforeUnlinkSteam", initializer.RegisterBeforeUnlinkSteam),
		RestrictAPIFunctionAccess("RegisterBeforeUpdateAccount", initializer.RegisterBeforeUpdateAccount),
		RestrictAPIFunctionAccess("RegisterBeforeUpdateGroup", initializer.RegisterBeforeUpdateGroup),
		RestrictAPIFunctionAccess("RegisterBeforeValidatePurchaseApple", initializer.RegisterBeforeValidatePurchaseApple),
		RestrictAPIFunctionAccess("RegisterBeforeValidatePurchaseFacebookInstant", initializer.RegisterBeforeValidatePurchaseFacebookInstant),
		RestrictAPIFunctionAccess("RegisterBeforeValidatePurchaseGoogle", initializer.RegisterBeforeValidatePurchaseGoogle),
		RestrictAPIFunctionAccess("RegisterBeforeValidatePurchaseHuawei", initializer.RegisterBeforeValidatePurchaseHuawei),
		RestrictAPIFunctionAccess("RegisterBeforeValidateSubscriptionApple", initializer.RegisterBeforeValidateSubscriptionApple),
		RestrictAPIFunctionAccess("RegisterBeforeValidateSubscriptionGoogle", initializer.RegisterBeforeValidateSubscriptionGoogle),
		RestrictAPIFunctionAccess("RegisterBeforeWriteLeaderboardRecord", initializer.RegisterBeforeWriteLeaderboardRecord),
		//RestrictAPIFunctionAccess("RegisterBeforeWriteStorageObjects", initializer.RegisterBeforeWriteStorageObjects),
		RestrictAPIFunctionAccess("RegisterBeforeWriteTournamentRecord", initializer.RegisterBeforeWriteTournamentRecord),
	}

	for _, rtMessage := range rtMessages {
		if err := initializer.RegisterBeforeRt(rtMessage, func(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, envelope *rtapi.Envelope) (*rtapi.Envelope, error) {
			return nil, nil
		}); err != nil {
			registrations = append(registrations, fmt.Errorf("RegisterBeforeRt(%s): %w", rtMessage, err))
		}
	}

	// Join reports every failed registration and returns nil when all succeeded.
	return errors.Join(registrations...)
}

// AfterListMatchesHook filters match data based on user permissions.
//   - Complete match data is shown only for guilds where user has audit role OR is the server host
//   - Global operators can see client IPs
//   - Player location (client IPs, geohashes) is shown only to global operators and members of
//     Global Private Data Access; everyone else gets RedactPlayerLocation()
//   - Where a game server is (endpoint id, geohash, coordinates, ASN) is shown to the same
//     callers; everyone else gets RedactServerLocation()
//   - Public match label data is available for any guild the user is a member of
//   - Suspended users see no match data except for servers they run
//
// The API drops an after-hook's error and sends the answer as the hook left it, so
// the matches are taken out of it first: when this fails, none is sent. When only
// the guilds' roles cannot be read, the user is taken to be suspended in his guilds.
func AfterListMatchesHook(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, out *api.MatchList, in *api.ListMatchesRequest) error {
	if out == nil || len(out.Matches) == 0 {
		return nil
	}
	matches := out.Matches
	out.Matches = nil

	// Get user ID from context
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		// No user context - return minimal data
		public := &api.MatchList{Matches: matches}
		if err := filterMatchesForAnonymous(public); err != nil {
			return err
		}
		out.Matches = public.Matches
		return nil
	}

	// Get session vars for permission checks
	vars, err := intents.SessionVarsFromRuntimeContext(ctx)
	if err != nil {
		logger.Error("Failed to parse session variables", zap.Error(err))
		return err
	}

	isGlobalOperatorIntent := vars != nil && vars.Intents.IsGlobalOperator

	// Fetch user's guild memberships and roles
	userGroups, _, err := nk.UserGroupsList(ctx, userID, 100, nil, "")
	if err != nil {
		logger.Error("Failed to fetch user groups", zap.Error(err))
		return err
	}

	// Build a map of group IDs the user is a member of
	memberGroupIDs := make(map[string]bool)
	isGlobalOperatorMember := false
	hasPrivateDataAccess := false
	for _, ug := range userGroups {
		if ug.State != nil && ug.State.Value <= 2 { // Member, Admin, or Superadmin
			memberGroupIDs[ug.Group.Id] = true
			if ug.Group != nil && ug.Group.Name == GroupGlobalOperators {
				isGlobalOperatorMember = true
			}
			if ug.Group != nil && ug.Group.Name == GroupGlobalPrivateDataAccess {
				hasPrivateDataAccess = true
			}
		}
	}

	isGlobalOperator := isGlobalOperatorIntent || isGlobalOperatorMember

	// Fetch guild groups for role checking
	groupIDs := make([]string, 0, len(memberGroupIDs))
	for gid := range memberGroupIDs {
		groupIDs = append(groupIDs, gid)
	}

	guildGroups := make(map[string]*GuildGroup)
	suspendedGroupIDs := make(map[string]bool)

	if len(groupIDs) > 0 {
		ggs, err := GuildGroupsLoad(ctx, nk, groupIDs)
		if err != nil {
			// Without them it is not known where the user is suspended: take it that he is in all of his guilds.
			logger.Error("Failed to load guild groups", zap.Error(err))
			for _, gid := range groupIDs {
				suspendedGroupIDs[gid] = true
			}
		}
		for _, gg := range ggs {
			guildGroups[gg.ID().String()] = gg
			if gg.IsSuspended(userID, nil) {
				suspendedGroupIDs[gg.ID().String()] = true
			}
		}
	}

	// Filter each match based on permissions
	filteredMatches := make([]*api.Match, 0, len(matches))
	for _, match := range matches {
		filteredMatch := filterMatchForUser(match, userID, isGlobalOperator, hasPrivateDataAccess, guildGroups, suspendedGroupIDs, memberGroupIDs)
		if filteredMatch != nil {
			filteredMatches = append(filteredMatches, filteredMatch)
		}
	}

	out.Matches = filteredMatches
	return nil
}

func filterMatchesForAnonymous(out *api.MatchList) error {
	// For anonymous users, only show public match data with minimal info
	filteredMatches := make([]*api.Match, 0, len(out.Matches))
	for _, match := range out.Matches {
		if match.Label == nil {
			continue
		}
		// Parse the label
		label := &MatchLabel{}
		if err := json.Unmarshal([]byte(match.Label.Value), label); err != nil {
			continue
		}

		// Only show public matches
		if !label.IsPublic() {
			continue
		}

		// Create a sanitized public label
		publicLabel := label.PublicView()
		labelJSON, _ := json.Marshal(publicLabel)

		filteredMatches = append(filteredMatches, &api.Match{
			MatchId:       match.MatchId,
			Authoritative: match.Authoritative,
			Label:         &wrapperspb.StringValue{Value: string(labelJSON)},
			Size:          match.Size,
			TickRate:      match.TickRate,
			HandlerName:   match.HandlerName,
		})
	}
	out.Matches = filteredMatches
	return nil
}

func filterMatchForUser(match *api.Match, userID string, isGlobalOperator, hasPrivateDataAccess bool, guildGroups map[string]*GuildGroup, suspendedGroupIDs, memberGroupIDs map[string]bool) *api.Match {
	// Parse the label
	if match.Label == nil {
		return nil
	}
	label := &MatchLabel{}
	if err := json.Unmarshal([]byte(match.Label.Value), label); err != nil {
		return nil
	}

	// Check if user is the server host
	isServerHost := label.GameServer != nil && label.GameServer.OperatorID.String() == userID

	// Get the guild ID for this match
	var matchGroupID string
	if label.GroupID != nil {
		matchGroupID = label.GroupID.String()
	}

	// Check if user is suspended from this guild
	isSuspended := suspendedGroupIDs[matchGroupID]

	// If suspended and not the server host, hide the match
	if isSuspended && !isServerHost {
		return nil
	}

	// Check if user is a member of this guild
	isMember := memberGroupIDs[matchGroupID]

	// Check if user has audit role in this guild
	isAuditor := false
	if gg, ok := guildGroups[matchGroupID]; ok {
		isAuditor = gg.IsAuditor(userID) || gg.IsEnforcer(userID)
	}

	// Global operators can see all match data
	canSeeFullData := isGlobalOperator || isServerHost || isAuditor

	// Can see the server endpoint only if global operator
	canSeeClientIPs := isGlobalOperator

	// Can see player location (client IPs, geohashes) and server location
	// (endpoint id, geohash, coordinates, ASN) only if global operator or in
	// the Global Private Data Access group.
	canSeeLocation := isGlobalOperator || hasPrivateDataAccess

	// Create filtered label based on permissions
	var labelJSON []byte
	var err error
	if canSeeFullData {
		filteredLabel := createFullMatchLabel(label, canSeeClientIPs)
		if !canSeeLocation {
			filteredLabel = filteredLabel.RedactPlayerLocation().RedactServerLocation()
		}
		labelJSON, err = json.Marshal(filteredLabel)
	} else if isMember || label.IsPublic() {
		publicLabel := createPublicMatchLabel(label)
		labelJSON, err = json.Marshal(publicLabel)
	} else {
		// User can't see this match at all
		return nil
	}

	if err != nil {
		return nil
	}

	return &api.Match{
		MatchId:       match.MatchId,
		Authoritative: match.Authoritative,
		Label:         &wrapperspb.StringValue{Value: string(labelJSON)},
		Size:          match.Size,
		TickRate:      match.TickRate,
		HandlerName:   match.HandlerName,
	}
}

// PublicMatchLabel contains only publicly visible match information
type PublicMatchLabel struct {
	ID          MatchID   `json:"id"`
	Open        bool      `json:"open"`
	LobbyType   LobbyType `json:"lobby_type"`
	Mode        string    `json:"mode,omitempty"`
	Level       string    `json:"level,omitempty"`
	Size        int       `json:"size"`
	PlayerCount int       `json:"player_count"`
	TeamSize    int       `json:"team_size,omitempty"`
	MaxSize     int       `json:"limit,omitempty"`
	PlayerLimit int       `json:"player_limit,omitempty"`
	GroupID     string    `json:"group_id,omitempty"`
	StartTime   string    `json:"start_time,omitempty"`
	CreatedAt   string    `json:"created_at,omitempty"`
	RatingMu    float64   `json:"rating_mu,omitempty"`
	// Server location info (no IPs)
	ServerRegion  string `json:"server_region,omitempty"`
	ServerCity    string `json:"server_city,omitempty"`
	ServerCountry string `json:"server_country,omitempty"`
}

func createPublicMatchLabel(label *MatchLabel) *PublicMatchLabel {
	public := &PublicMatchLabel{
		ID:          label.ID,
		Open:        label.Open,
		LobbyType:   label.LobbyType,
		Mode:        label.Mode.String(),
		Level:       label.Level.String(),
		Size:        label.Size,
		PlayerCount: label.PlayerCount,
		TeamSize:    label.TeamSize,
		MaxSize:     label.MaxSize,
		PlayerLimit: label.PlayerLimit,
		RatingMu:    label.RatingMu,
	}

	if label.GroupID != nil {
		public.GroupID = label.GroupID.String()
	}

	if !label.StartTime.IsZero() {
		public.StartTime = label.StartTime.Format("2006-01-02T15:04:05Z07:00")
	}
	if !label.CreatedAt.IsZero() {
		public.CreatedAt = label.CreatedAt.Format("2006-01-02T15:04:05Z07:00")
	}

	// Add server location but not IP
	if label.GameServer != nil {
		public.ServerRegion = label.GameServer.DefaultRegion
		public.ServerCity = label.GameServer.City
		public.ServerCountry = label.GameServer.CountryCode
	}

	return public
}

func createFullMatchLabel(label *MatchLabel, includeClientIPs bool) *MatchLabel {
	// Return the full label, but potentially redact IPs if not authorized
	if !includeClientIPs && label.GameServer != nil {
		// Create a copy with redacted endpoint
		labelCopy := *label
		serverCopy := *label.GameServer
		serverCopy.Endpoint = evr.Endpoint{} // Redact the endpoint (contains IPs)
		labelCopy.GameServer = &serverCopy
		return &labelCopy
	}
	return label
}
