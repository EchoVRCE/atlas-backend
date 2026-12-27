package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

// enforceJoinSuspension checks whether the joining player is suspended from the
// match's guild. This runs at the seat — the chokepoint ALL join paths pass
// through — so no path can bypass enforcement regardless of how the player
// arrived (matchmaker, backfill, setnextmatch, spectate, social priority join).
//
// Fail-closed: if enforcement state cannot be loaded, the join is rejected.
func enforceJoinSuspension(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, ggRegistry *GuildGroupRegistry, label *MatchLabel, session Session) error {
	groupID := label.GetGroupID()
	if groupID.IsNil() {
		return nil
	}

	params, ok := LoadParams(session.Context())
	if !ok {
		// No session params → can't verify → fail closed.
		return NewLobbyError(KickedFromLobbyGroup, "unable to verify suspension status")
	}

	userID := session.UserID().String()
	groupIDStr := groupID.String()

	// 1. Role-based suspension (guild role check — instant, no storage read).
	gg := ggRegistry.Get(groupIDStr)
	if gg != nil && gg.IsSuspended(userID, &params.xpID) {
		return NewLobbyError(KickedFromLobbyGroup, roleSuspensionUserMessage(gg.Name()))
	}

	// 2. Enforcement journal suspension — fresh read from storage to catch
	//    suspensions issued after login.
	journals, err := EnforcementJournalsLoad(ctx, nk, params.enforcementUserIDs)
	if err != nil {
		logger.Error("seat enforcement: failed to load journals",
			zap.String("uid", userID), zap.String("gid", groupIDStr), zap.Error(err))
		return NewLobbyError(KickedFromLobbyGroup, "unable to verify suspension status")
	}

	record, _, err := joinSuspension(userID, groupIDStr, label.Mode, journals, params, gg, ggRegistry)
	if err != nil {
		logger.Error("seat enforcement: failed to check suspensions",
			zap.String("uid", userID), zap.String("gid", groupIDStr), zap.Error(err))
		return NewLobbyError(KickedFromLobbyGroup, "unable to verify suspension status")
	}
	if record.Expiry.IsZero() {
		return nil
	}

	logSuspensionRefusal(logger, "seat enforcement: rejected suspended player", userID, groupIDStr, label.Mode, record)

	return NewLobbyError(KickedFromLobbyGroup, suspensionRefusalMessage(record, userID))
}

// joinSuspension returns the suspension that refuses the player in the guild and
// mode, if one does: the zero record means that none does. Both gates, the lobby
// request (lobbyAuthorize) and the seat (enforceJoinSuspension), decide by it.
//
// The merged result of CheckEnforcementSuspensions keeps one record per (group,
// mode): whichever expires last, the player's or an alt's. An alt's record that
// may not refuse this player can occupy the slot while another one is active
// too, so where it is passed over, what is left is asked again. An alt's record
// is passed over when
//   - the player is exempt from the suspensions of alts, or the guild does not
//     reject them: only the player's own record is left;
//   - the alt is linked by internet addresses only (addressOnlyAltIDs): the
//     player's own and those of the other alts are left.
//
// allowed is the alt's record that the guild is told was passed over, or zero.
func joinSuspension(userID, groupID string, mode evr.Symbol, journals GuildEnforcementJournalList, params *SessionParameters, gg *GuildGroup, ggRegistry *GuildGroupRegistry) (refusing, allowed GuildEnforcementRecord, err error) {
	inheritanceMap := ggRegistry.InheritanceByParentGroupID()
	inForce := func(enforcements ActiveGuildEnforcements, err error) (GuildEnforcementRecord, error) {
		if r := enforcements[groupID][mode]; err == nil && !r.IsExpired() {
			return r, nil
		}
		return GuildEnforcementRecord{}, err
	}

	refusing, err = inForce(CheckEnforcementSuspensions(journals, inheritanceMap, ggRegistry.RequiresInheritedSuspensionReview))
	if err != nil || refusing.Expiry.IsZero() || refusing.UserID == userID {
		return refusing, allowed, err
	}

	guildIgnoresAlts := gg != nil && !gg.RejectPlayersWithSuspendedAlternates
	switch {
	case params.ignoreSuspensionsOfAltAccounts || guildIgnoresAlts:
		if !params.ignoreSuspensionsOfAltAccounts {
			allowed = refusing
		}
		refusing, err = inForce(CheckOwnEnforcementSuspensions(userID, journals, inheritanceMap, ggRegistry.RequiresInheritedSuspensionReview))

	case slices.Contains(params.addressOnlyAltIDs, refusing.UserID):
		passedOver := refusing
		others := maps.Clone(journals)
		for _, altID := range params.addressOnlyAltIDs {
			delete(others, altID)
		}
		refusing, err = inForce(CheckEnforcementSuspensions(others, inheritanceMap, ggRegistry.RequiresInheritedSuspensionReview))
		if refusing.Expiry.IsZero() {
			allowed = passedOver
		}
	}
	return refusing, allowed, err
}

// firstAddressOnlyAlt reports whether the guild is still to be told, in this
// session, of a suspended alt that was let pass because it is linked by internet
// addresses only. A player asks for a lobby many times in one session.
func (p *SessionParameters) firstAddressOnlyAlt(groupID string) bool {
	p.addressOnlyAltToldMu.Lock()
	defer p.addressOnlyAltToldMu.Unlock()
	if p.addressOnlyAltTold[groupID] {
		return false
	}
	if p.addressOnlyAltTold == nil {
		p.addressOnlyAltTold = make(map[string]bool)
	}
	p.addressOnlyAltTold[groupID] = true
	return true
}

// addressOnlyAltAuditMessage is what the guild is told then. The suspended
// account is named by its user ID, for ReplaceMentions to turn into a mention.
func addressOnlyAltAuditMessage(discordID, username, suspendedUsername string, suspension GuildEnforcementRecord) string {
	return fmt.Sprintf("Allowed <@%s> (%s), linked by internet address only to the suspended <@%s> (%s): `%s` (expires <t:%d:R>)",
		discordID, EscapeDiscordMarkdown(username), suspension.UserID, EscapeDiscordMarkdown(suspendedUsername), suspension.UserNoticeText, suspension.Expiry.Unix())
}

// linkedAccountSuspensionMessage is what a player is told whom another account's
// suspension keeps out. It says nothing of that account: not its name, nor why
// or for how long it is suspended.
const linkedAccountSuspensionMessage = "An account linked to yours is suspended here. Ask a moderator."

// suspensionRefusalMessage is what the game shows to a player whom the
// suspension refuses.
func suspensionRefusalMessage(record GuildEnforcementRecord, userID string) string {
	const maxMessageLength = 64

	if record.UserID != userID {
		return linkedAccountSuspensionMessage
	}

	reason := record.UserNoticeText
	if record.SuspensionExcludesPrivateLobbies() {
		reason = "Public Access Denied: " + reason
	}
	expires := fmt.Sprintf(" [exp: %s]", FormatDuration(time.Until(record.Expiry)))
	if len(reason)+len(expires) > maxMessageLength {
		reason = reason[:maxMessageLength-len(expires)-3] + "..."
	}
	return reason + expires
}

// suspensionReasonKind tells whose suspension refused a player: the player's own
// in this guild ("own"), the player's own in a guild that this one inherits from
// ("inherited"), or another account's ("linked_account").
func suspensionReasonKind(record GuildEnforcementRecord, userID, groupID string) string {
	switch {
	case record.UserID != userID:
		return "linked_account"
	case record.GroupID != groupID:
		return "inherited"
	default:
		return "own"
	}
}

func logSuspensionRefusal(logger *zap.Logger, message, userID, groupID string, mode evr.Symbol, record GuildEnforcementRecord) {
	logger.Warn(message,
		zap.String("uid", userID),
		zap.String("gid", groupID),
		zap.String("mode", mode.String()),
		zap.Bool("is_alt", record.UserID != userID),
		zap.String("reason_kind", suspensionReasonKind(record, userID, groupID)),
	)
}
