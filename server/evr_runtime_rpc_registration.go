package server

import (
	"context"
	"database/sql"

	"github.com/heroiclabs/nakama-common/runtime"
)

// buildEVRRPCRegistrations returns the declarative table of all EVR RPC endpoints
// with their handlers and permissions. This declarative approach ensures endpoint
// IDs are defined only once, and lets tests inspect the table without registering.
func buildEVRRPCRegistrations(rpcHandler *RPCHandler, sbmm *SkillBasedMatchmaker) []RPCRegistration {
	return []RPCRegistration{
		// Account management
		// account/search - Global operators, guild auditors and guild enforcers (checked in RPC)
		{
			ID:      "account/search",
			Handler: AccountSearchRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		// account/lookup - Authenticated users who share a guild
		{
			ID:      "account/lookup",
			Handler: rpcHandler.AccountLookupRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user, validated via shared guild
			},
		},
		{
			ID:      "account/authenticate/password",
			Handler: AuthenticatePasswordRPC,
			Permission: &RPCPermission{
				RequireAuth:   false,
				AllowedGroups: []string{}, // Public - no authentication required
			},
		},
		{
			ID:      "security/manifest",
			Handler: SecurityManifestRPC,
			Permission: &RPCPermission{
				RequireAuth:   false,
				AllowedGroups: []string{}, // Public - no authentication required
			},
		},
		// account/break_alternates - Global operators only
		{
			ID:      "account/break_alternates",
			Handler: BreakAlternatesRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
			},
		},
		// account/alternates - Global operators only, as the bot shows them
		{
			ID:      "account/alternates",
			Handler: AccountAlternatesRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
			},
		},
		// cgnat/cleanup - Break false-positive alt links from CGNAT IPs
		{
			ID:      "cgnat/cleanup",
			Handler: CGNATCleanupRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
			},
		},

		// Leaderboards - Any authenticated user can view
		{
			ID:      "leaderboard/haystack",
			Handler: rpcHandler.LeaderboardHaystackRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user
			},
		},
		{
			ID:      "leaderboard/records",
			Handler: rpcHandler.LeaderboardRecordsListRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user
			},
		},

		// Device linking
		{ID: "link/device", Handler: LinkDeviceRpc},
		// link/usernamedevice - Any signed-in player, for the player's own account only (in RPC)
		{ID: "link/usernamedevice", Handler: LinkUserIdDeviceRpc, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "link", Handler: LinkingAppRpc},
		// account/unlink/device - A player's own headset, any account's for a global operator (in RPC)
		{ID: "account/unlink/device", Handler: AccountUnlinkDeviceRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// signin/discord is how a caller without a session signs in, so it cannot
		// require one (compare device/auth/request below).
		{ID: "signin/discord", Handler: DiscordSignInRpc, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},

		// Device code authentication (GitHub-style device flow)
		{ID: "device/auth/request", Handler: DeviceAuthRequestRpc, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},
		{ID: "device/auth/poll", Handler: DeviceAuthPollRpc, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},
		{ID: "device/auth/verify", Handler: DeviceAuthVerifyRpc, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "device/auth/refresh", Handler: DeviceAuthRefreshRpc, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},
		{ID: "device/auth/issue", Handler: DeviceAuthIssueRpc, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},

		// Party management (storage-backed)
		{ID: "party/create", Handler: PartyCreateRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/join", Handler: PartyJoinRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/leave", Handler: PartyLeaveRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/kick", Handler: PartyKickRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/promote", Handler: PartyPromoteRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/members", Handler: PartyListMembersRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/mine", Handler: PartyMineRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// In-game (SNS) party invite, for a client that sends it over REST (EVR-Runtime's friends panel).
		{ID: "party/invite", Handler: PartyInviteRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// Asking a friend who is in a lobby or match to let the caller join their party (EVR-Runtime).
		{ID: "party/request", Handler: PartyRequestRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/requests", Handler: PartyRequestsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "party/request/answer", Handler: PartyRequestAnswerRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// EVR-Runtime's friends page: where friends are, the last players met, a friend request to one of them.
		{ID: "friends/presence", Handler: FriendsPresenceRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "friends/recent", Handler: FriendsRecentRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "friends/request", Handler: FriendsRequestRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// Names for the account ids the in-game (SNS) party messages carry (EVR-Runtime's PARTY tab).
		{ID: "party/names", Handler: PartyNamesRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// Server-muted players in the caller's match, for the in-game red muted icon (EVR-Runtime).
		{ID: "mute/match", Handler: ServerMuteMatchRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},

		// Invite codes for the CREATE GAME / JOIN VIA CODE wizard (ADR 0017). Any
		// signed-in player may use them; the guild checks run inside create, and
		// the join that follows a resolve runs the usual guild authorization.
		{ID: "invite/create", Handler: withInviteRecord("create", InviteCreateRPC), Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "invite/resolve", Handler: withInviteRecord("resolve", InviteResolveRPC), Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "invite/revoke", Handler: withInviteRecord("revoke", InviteRevokeRPC), Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "invite/regions", Handler: withInviteRecord("regions", InviteRegionsRPC), Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "invite/guilds", Handler: InviteGuildsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "echo/configs", Handler: EchoConfigsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},

		// Match management
		{ID: "match/public", Handler: rpcHandler.MatchListPublicRPC, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},
		{ID: "match", Handler: MatchRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// match/prepare - Global ops and users with allocator role
		{
			ID:      "match/prepare",
			Handler: PrepareMatchRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		// match/allocate - Global ops, global bots, and users with the guild allocator role.
		// Gate is delegated to the handler's own IsAllocator check (mirrors match/prepare);
		// a group-restricted middleware list here would reject allocator-role users before the handler runs.
		{ID: "match/allocate", Handler: AllocateMatchRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// match/terminate - Global ops, guild enforcers, match creator, server owner
		{
			ID:      "match/terminate",
			Handler: shutdownMatchRpc,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		// match/build - Global operators only: it starts a match with whatever players the caller names
		{ID: "match/build", Handler: BuildMatchRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{GroupGlobalOperators}}},

		// Player management
		// player/setnextmatch - Players can set their own, auditors/enforcers can set others
		{
			ID:      "player/setnextmatch",
			Handler: SetNextMatchRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{ID: "player/statistics", Handler: PlayerStatisticsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// player/report - Any authenticated user (rate-limit, self-report rejection, and validation enforced in handler)
		{ID: "player/report", Handler: PlayerReportRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// player/kick - Global ops, guild enforcers, match creator, server owner
		{
			ID:      "player/kick",
			Handler: KickPlayerRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		// player/settings/default_guild - The caller's own setting, a guild they are in (in RPC)
		{ID: "player/settings/default_guild", Handler: PlayerDefaultGuildRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "player/profile", Handler: UserServerProfileRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// player/matchlock - Global ops and guild moderators
		{
			ID:      "player/matchlock",
			Handler: MatchLockRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
				// TODO: Add role-based check for guild moderators
			},
		},
		{
			ID:      "player/matchlock/status",
			Handler: GetMatchLockStatusRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
				// TODO: Add role-based check for guild moderators
			},
		},

		// Player outfits - Owner only
		{
			ID:      "player/outfit/save",
			Handler: PlayerOutfitSaveRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user (owner check in RPC)
				// TODO: Add owner validation in middleware
			},
		},
		{
			ID:      "player/outfit/list",
			Handler: PlayerOutfitListRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user (owner check in RPC)
				// TODO: Add owner validation in middleware
			},
		},
		{
			ID:      "player/outfit/load",
			Handler: PlayerOutfitLoadRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user (owner check in RPC)
				// TODO: Add owner validation in middleware
			},
		},
		{
			ID:      "player/outfit/delete",
			Handler: PlayerOutfitDeleteRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user (owner check in RPC)
				// TODO: Add owner validation in middleware
			},
		},

		// Admin impersonation - Global developers only
		{ID: "admin/impersonate", Handler: ImpersonateRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{GroupGlobalDevelopers}}},

		// EVR service status
		{ID: "evr/servicestatus", Handler: rpcHandler.ServiceStatusRPC, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},
		{ID: "healthcheck", Handler: HealthCheckRPC, Permission: &RPCPermission{RequireAuth: false, AllowedGroups: []string{}}},

		// Global service settings - Global operators only
		{ID: "service/settings", Handler: ServiceSettingsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{GroupGlobalOperators}}},

		// Matchmaking
		{ID: "matchmaking/settings", Handler: MatchmakingSettingsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// matchmaker/stream, matchmaker/candidates - Global operators only: they give every queued player's matchmaking data
		{ID: "matchmaker/stream", Handler: MatchmakerStreamRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{GroupGlobalOperators}}},
		// matchmaker/state - Global operators get every ticket, anyone else only the tickets they are on (in RPC)
		{
			ID:      "matchmaker/state",
			Handler: MatchmakerStateRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user, filtered in RPC
			},
		},
		{ID: "matchmaker/candidates", Handler: MatchmakerCandidatesRPCFactory(sbmm), Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{GroupGlobalOperators}}},
		{ID: "matchmaker/config", Handler: MatchmakerConfigRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},

		// Stream management - Global operators only
		{ID: "stream/join", Handler: StreamJoinRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{GroupGlobalOperators}}},

		// Server management
		{ID: "server/score", Handler: ServerScoreRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// server/scores - Any authenticated user
		{
			ID:      "server/scores",
			Handler: ServerScoresRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Any authenticated user
			},
		},

		{
			ID:      "guildgroup",
			Handler: GuildGroupGetRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/lookup",
			Handler: GuildGroupLookupRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/update",
			Handler: GuildGroupUpdateRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/roles/update",
			Handler: GuildGroupRolesUpdateRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/transfer",
			Handler: GuildGroupTransferOwnershipRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/leave",
			Handler: GuildGroupLeaveRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/delete",
			Handler: GuildGroupDeleteRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/group/audit_log",
			Handler: GuildGroupAuditLogRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Permission checked in handler (owner, enforcer, auditor, or global op)
			},
		},
		{
			ID:      "developer/guild/application/list",
			Handler: GuildApplicationListRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "developer/guild/application/revoke",
			Handler: GuildApplicationRevokeRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "guild/discord/roles",
			Handler: rpcHandler.GuildDiscordRolesRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},

		// player/avatars - Global operators, and guild owners and enforcers for the players in their guilds
		{ID: "player/avatars", Handler: PlayerAvatarsRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		// guild/player/roles - One's own guilds and roles; another player's in the guilds the caller is staff of (in RPC)
		{ID: "guild/player/roles", Handler: GuildPlayerRolesRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},

		// Guild player rename - Global operators or guild enforcers
		{
			ID:      "guild/player/rename",
			Handler: GuildPlayerRenameRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Permission checked in handler (global op or guild enforcer)
			},
		},
		{
			ID:      "guild/player/ign",
			Handler: GuildPlayerIGNRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{}, // Permission checked in handler (global op or guild enforcer)
			},
		},

		// Enforcement - Global Operators or guild enforcers
		{
			ID:      "enforcement/kick",
			Handler: EnforcementKickRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{ID: "enforcement/mute", Handler: EnforcementMuteRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "enforcement/mutes", Handler: EnforcementMutesRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{
			ID:      "enforcement/journals",
			Handler: EnforcementJournalListRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "enforcement/record/edit",
			Handler: EnforcementRecordEditRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "enforcement/inherited/review",
			Handler: EnforcementInheritedReviewRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},

		// Early quit - Users can view their own, operators can view any
		{
			ID:      "earlyquit/history",
			Handler: EarlyQuitHistoryRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		// Early quit management - Enforcers/operators only
		{
			ID:      "earlyquit/view",
			Handler: EarlyQuitViewRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},
		{
			ID:      "earlyquit/modify",
			Handler: EarlyQuitModifyRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},

		// Client role — any authenticated user
		{
			ID:      "get_client_role",
			Handler: GetClientRoleRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{},
			},
		},

		// TOT test upload — Global Testers admin only (enforced inside handler)
		{
			ID:      "tot/tests/upload",
			Handler: TotTestsUploadRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalTesters},
			},
		},
		// TOT test list — any Global Tester
		{
			ID:      "tot/tests/list",
			Handler: TotTestsListRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalTesters},
			},
		},
		// TOT test create/update/delete — Global Tester admin only (enforced inside handler)
		{
			ID:      "tot/tests/create",
			Handler: TotTestsCreateRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalTesters},
			},
		},
		{
			ID:      "tot/tests/update",
			Handler: TotTestsUpdateRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalTesters},
			},
		},
		{
			ID:      "tot/tests/delete",
			Handler: TotTestsDeleteRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalTesters},
			},
		},

		// Legacy/misc
		{ID: "importloadouts", Handler: ImportLoadoutsRpc, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},
		{ID: "forcecheck", Handler: CheckForceUserRPC, Permission: &RPCPermission{RequireAuth: true, AllowedGroups: []string{}}},

		// MMR management - Global Operators only
		{
			ID:      "player/mmr/get",
			Handler: GetMMRRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
			},
		},
		{
			ID:      "player/mmr/update",
			Handler: UpdateMMRRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
			},
		},
		{
			ID:      "player/mmr/static",
			Handler: SetStaticMMRRPC,
			Permission: &RPCPermission{
				RequireAuth:   true,
				AllowedGroups: []string{GroupGlobalOperators},
			},
		},
	}
}

// RegisterEVRRPCs registers all EVR RPC endpoints with authorization middleware
func RegisterEVRRPCs(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, initializer runtime.Initializer, rpcHandler *RPCHandler, sbmm *SkillBasedMatchmaker) error {
	rpcs := buildEVRRPCRegistrations(rpcHandler, sbmm)

	// Register RPCs with authorization middleware
	for _, rpc := range rpcs {
		var perm RPCPermission
		if rpc.Permission != nil {
			perm = *rpc.Permission
		} else {
			perm = DefaultRPCPermission() // Default: Auth + Global Operators
		}

		wrappedRPC := WithRPCAuthorization(rpc.ID, perm, rpc.Handler)
		if err := initializer.RegisterRpc(rpc.ID, wrappedRPC); err != nil {
			return err
		}
	}

	return nil
}
