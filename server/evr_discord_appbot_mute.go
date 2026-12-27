package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/runtime"
	"go.uber.org/zap"
)

const serverMuteReasonMaxLen = 100

// serverMuteOutcome is what one /mute-player did.
type serverMuteOutcome struct {
	Record   *ServerMuteRecord // the new mute; nil when the command lifted mutes
	Previous *ServerMuteRecord // the mute that was active before, now lifted or replaced; nil when there was none
	Lifted   int               // mutes ended by a lift
	Matches  []serverMuteMatchResult
}

// parseServerMuteDuration reads /mute-player's duration: 0 lifts, anything else is 1s..ServerMuteMaxDuration.
func parseServerMuteDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("a duration is required (e.g. 30m, 2h, 3d), or 0 to lift the mute")
	}
	d, err := parseSuspensionDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, errors.New("the duration cannot be negative")
	}
	if d > ServerMuteMaxDuration {
		return 0, fmt.Errorf("a mute lasts at most %d days", int(ServerMuteMaxDuration/(24*time.Hour)))
	}
	return d, nil
}

// issueServerMute records (or, with a zero duration, lifts) the target's mute in the guild, then
// applies it to the matches the target is in now.
func issueServerMute(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, registry SessionRegistry, targetUserID, groupID, issuerUserID, issuerDiscordID string, duration time.Duration, reason string, allowPrivate bool) (*serverMuteOutcome, error) {
	journal, err := LoadServerMuteJournal(ctx, nk, targetUserID)
	if err != nil {
		return nil, fmt.Errorf("failed to read server mutes: %w", err)
	}
	out := &serverMuteOutcome{}
	now := time.Now()
	previous := journal.Active(groupID, now)
	if duration == 0 {
		out.Lifted = journal.Lift(groupID, issuerUserID, now)
	} else {
		r := journal.Add(groupID, issuerUserID, issuerDiscordID, reason, duration, allowPrivate, now)
		out.Record = &r
	}
	if previous != nil {
		r := *previous // a copy: it points into the journal
		out.Previous = &r
	}
	if out.Record != nil || out.Lifted > 0 {
		if err := StorableWrite(ctx, nk, targetUserID, journal); err != nil {
			return nil, fmt.Errorf("failed to save server mute: %w", err)
		}
	}
	// Applied even when nothing was lifted, so "0" also clears a mute the game server still holds because
	// lifting it on expiry failed.
	if registry != nil {
		out.Matches, err = applyServerMuteLive(ctx, logger, nk, registry, targetUserID, groupID)
		if err != nil && logger != nil {
			logger.Warn("Failed to apply server mute to a live match", zap.String("uid", targetUserID), zap.Error(err))
		}
	}
	return out, nil
}

// liveCounts is how many of the player's current matches in this guild the mute took effect in, and how many are on a
// game server that cannot mute voice.
func (o *serverMuteOutcome) liveCounts() (applied, unsupported int) {
	for _, m := range o.Matches {
		switch {
		case m.OtherGuild:
		case m.Supported && m.EntrantSent > 0:
			applied++
		case !m.Supported:
			unsupported++
		}
	}
	return applied, unsupported
}

// liveSummary says in a sentence what the mute did to the player's current matches.
func (o *serverMuteOutcome) liveSummary() string {
	applied, unsupported := o.liveCounts()
	switch {
	case applied > 0:
		return "Applied to the match they are in now."
	case unsupported > 0:
		return "They are in a match whose server cannot mute voice (only Rust servers can); it applies from their next match on one."
	default:
		return "They are not in one of this guild's matches; it applies when they join one."
	}
}

func (d *DiscordAppBot) mutePlayer(ctx context.Context, logger runtime.Logger, caller *discordgo.User, callerUserID, groupID string, target *discordgo.User, durationStr, reason string, allowPrivate bool) (string, error) {
	if target.Bot {
		return "Bots cannot be muted.", nil
	}
	targetUserID := d.cache.DiscordIDToUserID(target.ID)
	if targetUserID == "" {
		return fmt.Sprintf("<@%s> has no EchoVR account.", target.ID), nil
	}
	if groupID == "" {
		return "This guild is not registered.", nil
	}
	if len(reason) > serverMuteReasonMaxLen {
		return fmt.Sprintf("The reason is at most %d characters.", serverMuteReasonMaxLen), nil
	}
	duration, err := parseServerMuteDuration(durationStr)
	if err != nil {
		return "Duration: " + err.Error(), nil
	}

	var registry SessionRegistry
	if d.pipeline != nil {
		registry = d.pipeline.sessionRegistry
	} else if goNK, ok := d.nk.(*RuntimeGoNakamaModule); ok {
		registry = goNK.sessionRegistry
	}
	out, err := issueServerMute(ctx, RuntimeLoggerToZapLogger(logger), d.nk, registry, targetUserID, groupID, callerUserID, caller.ID, duration, reason, allowPrivate)
	if err != nil {
		return "", err
	}

	var reply, audit string
	if out.Record == nil {
		if out.Lifted == 0 {
			return fmt.Sprintf("<@%s> had no server mute in this guild. %s", target.ID, out.liveSummary()), nil
		}
		reply = fmt.Sprintf("Lifted the server mute on <@%s>. %s", target.ID, out.liveSummary())
		audit = fmt.Sprintf("<@%s> lifted the server mute on <@%s> (`%s`)", caller.ID, target.ID, targetUserID)
		if reason != "" {
			audit += ": " + reason
		}
	} else {
		where := "in every match"
		if allowPrivate {
			where = "except in private matches"
		}
		expires := fmt.Sprintf("<t:%d:R>", out.Record.ExpiresAt.Unix())
		reply = fmt.Sprintf("Server-muted <@%s> %s, until %s. %s", target.ID, where, expires, out.liveSummary())
		audit = fmt.Sprintf("<@%s> server-muted <@%s> (`%s`) %s, until %s", caller.ID, target.ID, targetUserID, where, expires)
		if reason != "" {
			audit += ": " + reason
		}
	}
	if _, err := d.LogAuditMessage(ctx, groupID, audit, false); err != nil {
		logger.Warn("Failed to log server mute to the audit channel: %v", err)
	}
	if err := d.sendServerMuteNotice(ctx, groupID, caller, target, targetUserID, out, reason); err != nil {
		logger.Warn("Failed to log server mute to the enforcement notice channel: %v", err)
	}
	return reply, nil
}

// sendServerMuteNotice logs a mute, or the lift of one, in the channel the guild's suspensions are logged in.
// A guild without that channel gets the audit message only, as for a suspension.
func (d *DiscordAppBot) sendServerMuteNotice(ctx context.Context, groupID string, caller, target *discordgo.User, targetUserID string, out *serverMuteOutcome, reason string) error {
	gg := d.guildGroupRegistry.Get(groupID)
	if gg == nil {
		return errors.New("group not found")
	}
	if gg.EnforcementNoticeChannelID == "" {
		return nil
	}
	// The mute is in force by now, so a name that does not load must not cost the notice.
	targetName := target.Username
	profile, profileErr := EVRProfileLoad(ctx, d.nk, targetUserID)
	if profileErr == nil {
		targetName = profile.GetGroupIGN(groupID)
	}
	_, err := d.dg.ChannelMessageSendComplex(gg.EnforcementNoticeChannelID, &discordgo.MessageSend{
		Embed:           createServerMuteNoticeEmbed(gg.Name(), caller, target.ID, targetName, out, reason),
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	return errors.Join(err, profileErr)
}

// createServerMuteNoticeEmbed is the notice of one /mute-player, in the style of the suspension notice.
func createServerMuteNoticeEmbed(guildName string, caller *discordgo.User, targetDiscordID, targetName string, out *serverMuteOutcome, reason string) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{
		Author: &discordgo.MessageEmbedAuthor{
			Name:    fmt.Sprintf("%s (%s)", caller.DisplayName(), caller.Username),
			IconURL: caller.AvatarURL(""),
		},
		Description: fmt.Sprintf("%s (<@!%s>)", EscapeDiscordMarkdown(targetName), targetDiscordID),
		Color:       0x9656ce,
		Footer:      &discordgo.MessageEmbedFooter{Text: "Confidential. Do not share."},
	}
	if out.Record != nil {
		embed.Title = "Server Mute"
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: guildName, Value: serverMuteDetails(out.Record, true, "")})
		if out.Previous != nil {
			embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Replaces", Value: serverMuteDetails(out.Previous, true, "")})
		}
		return embed
	}
	embed.Title = "Lifted Server Mute"
	details := fmt.Sprintf("<t:%d:R> by <@!%s>", time.Now().UTC().Unix(), caller.ID)
	if reason != "" {
		details += "\n- " + inlineCode(reason)
	}
	embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: guildName, Value: details})
	if out.Previous != nil {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Lifted Mute", Value: serverMuteDetails(out.Previous, true, "")})
	}
	return embed
}

// inlineCode is the text as Discord inline code, which a backtick in it would end early.
func inlineCode(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "'") + "`"
}

// serverMuteDetails describes a mute the way createSuspensionDetailsEmbedField describes a suspension.
// liftedByDiscordID is who ended it early, if known.
func serverMuteDetails(r *ServerMuteRecord, showIssuer bool, liftedByDiscordID string) string {
	expWord := "expires"
	if !time.Now().Before(r.ExpiresAt) {
		expWord = "expired"
	}
	duration := fmt.Sprintf("for **%s** (%s <t:%d:R>)", FormatDuration(r.ExpiresAt.Sub(r.CreatedAt)), expWord, r.ExpiresAt.UTC().Unix())
	if !r.LiftedAt.IsZero() {
		duration = "~~" + duration + "~~"
	}
	issuer := ""
	if showIssuer && r.IssuerDiscordID != "" {
		issuer = fmt.Sprintf(" by <@!%s>", r.IssuerDiscordID)
	}
	lines := []string{fmt.Sprintf("<t:%d:R>%s %s:", r.CreatedAt.UTC().Unix(), issuer, duration)}
	if r.Reason != "" {
		lines = append(lines, "- "+inlineCode(r.Reason))
	} else {
		lines = append(lines, "- no reason given")
	}
	if r.AllowPrivate {
		lines = append(lines, "- can speak in private matches")
	}
	if !r.LiftedAt.IsZero() {
		by := ""
		if showIssuer && liftedByDiscordID != "" {
			by = fmt.Sprintf(" by <@!%s>", liftedByDiscordID)
		}
		lines = append(lines, fmt.Sprintf("- lifted%s <t:%d:R>", by, r.LiftedAt.UTC().Unix()))
	}
	return strings.Join(lines, "\n")
}
