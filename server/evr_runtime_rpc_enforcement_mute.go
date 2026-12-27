package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// EnforcementMuteRequest is enforcement/mute's request.
type EnforcementMuteRequest struct {
	GroupID      string `json:"group_id"`
	TargetUserID string `json:"target_user_id"`
	Duration     string `json:"duration"`                // e.g. 30m, 2h, 3d; "0" lifts the mute
	Reason       string `json:"reason,omitempty"`        // up to serverMuteReasonMaxLen characters
	AllowPrivate bool   `json:"allow_private,omitempty"` // the player can still speak in private matches
}

// EnforcementMuteResponse is enforcement/mute's response.
type EnforcementMuteResponse struct {
	Muted       bool  `json:"muted"`
	ExpiresAt   int64 `json:"expires_at"`  // unix seconds; 0 when the mute was lifted
	Lifted      int   `json:"lifted"`      // mutes ended by a lift
	Applied     int   `json:"applied"`     // the player's current matches in this guild where it took effect
	Unsupported int   `json:"unsupported"` // and those whose game server cannot mute voice
}

// EnforcementMutesRequest is enforcement/mutes' request.
type EnforcementMutesRequest struct {
	GroupID      string `json:"group_id"`
	TargetUserID string `json:"target_user_id"`
}

// EnforcementMute is one active mute in enforcement/mutes' response.
type EnforcementMute struct {
	Reason       string `json:"reason"`
	ExpiresAt    int64  `json:"expires_at"` // unix seconds
	AllowPrivate bool   `json:"allow_private"`
}

// EnforcementMutesResponse is enforcement/mutes' response.
type EnforcementMutesResponse struct {
	Mutes []EnforcementMute `json:"mutes"`
}

// EnforcementMuteRPC (enforcement/mute) is /mute-player for the web portal: it mutes a player's voice in a guild, or
// lifts the mute. Callers are global operators and the guild's enforcers. The portal shows error messages as they are.
func EnforcementMuteRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	var request EnforcementMuteRequest
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("Invalid request payload", StatusInvalidArgument)
	}
	callerUserID, gg, err := authorizeServerMuteRPC(ctx, logger, db, nk, &request.GroupID, &request.TargetUserID)
	if err != nil {
		return "", err
	}

	// On one line, so that it cannot pass for a second entry in the audit channel.
	reason := strings.Join(strings.Fields(request.Reason), " ")
	if utf8.RuneCountInString(reason) > serverMuteReasonMaxLen {
		return "", runtime.NewError(fmt.Sprintf("The reason is at most %d characters.", serverMuteReasonMaxLen), StatusInvalidArgument)
	}
	duration, err := parseServerMuteDuration(request.Duration)
	if err != nil {
		return "", runtime.NewError("Duration: "+err.Error(), StatusInvalidArgument)
	}

	logger = logger.WithFields(map[string]any{"group_id": request.GroupID, "target_user_id": request.TargetUserID, "caller_user_id": callerUserID})

	if _, err := nk.AccountGetId(ctx, request.TargetUserID); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			return "", runtime.NewError("That player has no account.", StatusNotFound)
		}
		logger.WithField("error", err).Error("Failed to load the account of the player to mute")
		return "", runtime.NewError("Failed to load that player's account. Please try again.", StatusInternalError)
	}

	caller := &discordgo.User{Username: callerUserID}
	if account, err := nk.AccountGetId(ctx, callerUserID); err != nil {
		logger.WithField("error", err).Warn("Failed to load the enforcer's account for the server mute")
	} else {
		caller.ID, caller.Username = account.GetCustomId(), account.GetUser().GetUsername()
	}

	var registry SessionRegistry
	if goNK, ok := nk.(*RuntimeGoNakamaModule); ok {
		registry = goNK.sessionRegistry
	}
	out, err := issueServerMute(ctx, RuntimeLoggerToZapLogger(logger), nk, registry, request.TargetUserID, request.GroupID, callerUserID, caller.ID, duration, reason, request.AllowPrivate)
	if err != nil {
		logger.WithField("error", err).Error("Failed to issue server mute")
		return "", runtime.NewError("Failed to save the mute. Please try again.", StatusInternalError)
	}

	response := EnforcementMuteResponse{Muted: out.Record != nil, Lifted: out.Lifted}
	response.Applied, response.Unsupported = out.liveCounts()
	if out.Record != nil {
		response.ExpiresAt = out.Record.ExpiresAt.Unix()
	}

	sendRPCAuditMessage(ctx, logger, nk, "enforcement/mute", request.GroupID, callerUserID,
		fmt.Sprintf("target_user_id=%s duration=%s allow_private=%t lifted=%d reason=%q", request.TargetUserID, duration, request.AllowPrivate, out.Lifted, EscapeDiscordMarkdown(reason)))
	// A lift that found nothing to lift is no news.
	if out.Record != nil || out.Lifted > 0 {
		sendRPCServerMuteNotice(ctx, logger, gg, caller, request.TargetUserID, out, reason)
	}

	data, err := json.Marshal(response)
	if err != nil {
		return "", runtime.NewError("Failed to create response", StatusInternalError)
	}
	return string(data), nil
}

// EnforcementMutesRPC (enforcement/mutes) lists a player's active mutes in one guild, to those who can mute there.
func EnforcementMutesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	var request EnforcementMutesRequest
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("Invalid request payload", StatusInvalidArgument)
	}
	if _, _, err := authorizeServerMuteRPC(ctx, logger, db, nk, &request.GroupID, &request.TargetUserID); err != nil {
		return "", err
	}
	journal, err := LoadServerMuteJournal(ctx, nk, request.TargetUserID)
	if err != nil {
		logger.WithFields(map[string]any{"error": err, "target_user_id": request.TargetUserID}).Error("Failed to read server mutes")
		return "", runtime.NewError("Failed to read that player's mutes. Please try again.", StatusInternalError)
	}
	response := EnforcementMutesResponse{Mutes: []EnforcementMute{}}
	now := time.Now()
	for i := range journal.Records {
		if r := &journal.Records[i]; r.GroupID == request.GroupID && r.IsActive(now) {
			response.Mutes = append(response.Mutes, EnforcementMute{Reason: r.Reason, ExpiresAt: r.ExpiresAt.Unix(), AllowPrivate: r.AllowPrivate})
		}
	}
	data, err := json.Marshal(response)
	if err != nil {
		return "", runtime.NewError("Failed to create response", StatusInternalError)
	}
	return string(data), nil
}

// authorizeServerMuteRPC requires the caller to be a global operator or an enforcer of the guild, as /mute-player does.
// It rewrites both ids in their canonical form, which is how mutes and matches are looked up.
func authorizeServerMuteRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, groupID, targetUserID *string) (string, *GuildGroup, error) {
	callerUserID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if callerUserID == "" {
		return "", nil, runtime.NewError("unauthorized", StatusUnauthenticated)
	}
	for name, id := range map[string]*string{"group_id": groupID, "target_user_id": targetUserID} {
		parsed := uuid.FromStringOrNil(*id)
		if parsed.IsNil() {
			return "", nil, runtime.NewError(name+" must be a valid ID", StatusInvalidArgument)
		}
		*id = parsed.String()
	}
	_, _, gg, err := RequireEnforcerOrOperator(ctx, db, nk, callerUserID, *groupID)
	if err != nil {
		var rerr *runtime.Error
		if errors.As(err, &rerr) {
			return "", nil, rerr
		}
		logger.WithFields(map[string]any{"error": err, "group_id": *groupID, "caller_user_id": callerUserID}).Error("Permission check failed")
		return "", nil, runtime.NewError("Failed to check your permissions in this guild.", StatusInternalError)
	}
	return callerUserID, gg, nil
}

// sendRPCServerMuteNotice logs a mute from the web portal where /mute-player logs it. The mute is saved by now, so a
// failure costs the notice and nothing else.
func sendRPCServerMuteNotice(ctx context.Context, logger runtime.Logger, gg *GuildGroup, caller *discordgo.User, targetUserID string, out *serverMuteOutcome, reason string) {
	d := globalAppBot.Load()
	if d == nil || d.dg == nil || d.guildGroupRegistry == nil || gg.EnforcementNoticeChannelID == "" {
		return
	}
	if caller.ID != "" {
		if user, err := d.dg.User(caller.ID); err != nil {
			logger.WithField("error", err).Warn("Failed to load the enforcer's Discord user for the server mute notice")
		} else if user.Username != "" {
			caller = user
		}
	}
	target := &discordgo.User{Username: targetUserID}
	if account, err := d.nk.AccountGetId(ctx, targetUserID); err != nil {
		logger.WithField("error", err).Warn("Failed to load the target's account for the server mute notice")
	} else {
		target.ID, target.Username = account.GetCustomId(), account.GetUser().GetUsername()
	}
	if err := d.sendServerMuteNotice(ctx, gg.IDStr(), caller, target, targetUserID, out, reason); err != nil {
		logger.WithField("error", err).Warn("Failed to log server mute to the enforcement notice channel")
	}
}
