package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/runtime"
)

// enforcementNotice is one kick, suspension or void, as it is logged in a guild's enforcement notice channel.
type enforcementNotice struct {
	Author              *discordgo.MessageEmbedAuthor // Who did it
	AuthorDiscordID     string
	TargetName          string // In-game name in this guild
	TargetDiscordID     string
	UserNotice          string
	Notes               string
	AllowPrivateLobbies bool
	Records             map[string][]GuildEnforcementRecord // By group ID; empty for a kick alone
	Voids               map[string]GuildEnforcementRecordVoid
}

// enforcementNoticeMessage is the notice and its Edit and Void buttons, the same for /kick-player and the web portal.
func (d *DiscordAppBot) enforcementNoticeMessage(gg *GuildGroup, n enforcementNotice) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	title := "Kicked Player"
	if len(n.Voids) > 0 {
		title = "Voided Suspension(s)"
	} else if len(n.Records) > 0 {
		title = fmt.Sprintf("Suspension: *%s*", Query.QuoteStringValue(n.TargetName))
	}
	descParts := []string{fmt.Sprintf("%s (<@!%s>)", EscapeDiscordMarkdown(n.TargetName), n.TargetDiscordID)}
	if n.AllowPrivateLobbies {
		descParts = append(descParts, "✅ **Private lobbies: allowed**")
	} else {
		descParts = append(descParts, "🚫 **Private lobbies: not allowed**")
	}

	embed := &discordgo.MessageEmbed{
		Author:      n.Author,
		Title:       title,
		Description: strings.Join(descParts, "\n"),
		Color:       0x9656ce,
		Fields:      []*discordgo.MessageEmbedField{},
		Footer: &discordgo.MessageEmbedFooter{
			Text: "Confidential. Do not share.",
		},
	}
	// Notes stay out of the channel when the guild restricts who sees them.
	showNotes := !gg.RestrictEnforcerNoteVisibility
	if len(n.Records) == 0 {
		// this is just a kick.
		parts := []string{
			fmt.Sprintf("<t:%d:R> by <@!%s>:", time.Now().UTC().Unix(), n.AuthorDiscordID),
			fmt.Sprintf("- `%s`", n.UserNotice),
		}
		if n.Notes != "" && showNotes {
			parts = append(parts, fmt.Sprintf("- *%s*", n.Notes))
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:   "Kick Details",
			Value:  strings.Join(parts, "\n"),
			Inline: true,
		})
	}

	var components []discordgo.MessageComponent
	for groupID, records := range n.Records {
		if len(records) == 0 {
			continue
		}
		name := groupID
		if group := d.guildGroupRegistry.Get(groupID); group != nil {
			name = group.Name()
		}
		embed.Fields = append(embed.Fields, createSuspensionDetailsEmbedField(name, records, n.Voids, true, showNotes, true, groupID, "", false))

		// Buttons for the first record only, to avoid clutter, and for none that is voided.
		if len(n.Voids) == 0 && len(components) == 0 {
			components = append(components, &discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				&discordgo.Button{
					Label:    "Edit",
					Style:    discordgo.PrimaryButton,
					CustomID: fmt.Sprintf("enf:e:%s:%s:%s", records[0].ID, gg.GuildID, n.TargetDiscordID),
				},
				&discordgo.Button{
					Label:    "Void",
					Style:    discordgo.DangerButton,
					CustomID: fmt.Sprintf("enf:v:%s:%s:%s", records[0].ID, gg.GuildID, n.TargetDiscordID),
				},
			}})
		}
	}
	return embed, components
}

func (d *DiscordAppBot) sendEnforcementNotice(channelID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) error {
	_, err := d.dg.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embed:           embed,
		Components:      components,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
	return err
}

// sendRPCEnforcementNotice logs what a moderator did on the web portal where /kick-player logs it. The action is saved
// by now, so a failure costs the notice and nothing else.
func sendRPCEnforcementNotice(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, gg *GuildGroup, enforcerUserID, targetUserID string, n enforcementNotice) {
	d := globalAppBot.Load()
	if d == nil || d.dg == nil || gg == nil || gg.EnforcementNoticeChannelID == "" {
		return
	}
	logger = logger.WithFields(map[string]any{"group_id": gg.IDStr(), "target_user_id": targetUserID, "enforcer_user_id": enforcerUserID})

	n.TargetName = targetUserID
	if profile, err := EVRProfileLoad(ctx, nk, targetUserID); err != nil {
		logger.WithField("error", err).Warn("Failed to load the target's profile for the enforcement notice")
	} else {
		n.TargetName, n.TargetDiscordID = profile.GetGroupIGN(gg.IDStr()), profile.DiscordID()
	}

	n.Author = &discordgo.MessageEmbedAuthor{Name: enforcerUserID}
	if account, err := nk.AccountGetId(ctx, enforcerUserID); err != nil {
		logger.WithField("error", err).Warn("Failed to load the enforcer's account for the enforcement notice")
	} else {
		n.Author.Name, n.AuthorDiscordID = account.GetUser().GetUsername(), account.GetCustomId()
	}
	if n.AuthorDiscordID != "" {
		if user, err := d.dg.User(n.AuthorDiscordID); err != nil {
			logger.WithField("error", err).Warn("Failed to load the enforcer's Discord user for the enforcement notice")
		} else if user.Username != "" {
			n.Author.Name, n.Author.IconURL = fmt.Sprintf("%s (%s)", user.DisplayName(), user.Username), user.AvatarURL("")
		}
	}

	embed, components := d.enforcementNoticeMessage(gg, n)
	if err := d.sendEnforcementNotice(gg.EnforcementNoticeChannelID, embed, components); err != nil {
		logger.WithField("error", err).Error("Failed to send enforcement notice")
	}
}
