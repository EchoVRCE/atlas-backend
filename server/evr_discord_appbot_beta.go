package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/runtime"
)

// /beta (global operators only) puts players in or out of GroupGlobalBetaTesters. Members get EVR-Runtime's beta
// channel (DevTest builds) at their next game start; see evr_runtime_channel_http.go.
//
//	/beta action:add    player:<member|username|EVR ID|Discord ID|account ID>
//	/beta action:remove player:<...>
//	/beta action:list

var betaCommand = &discordgo.ApplicationCommand{
	Name:        "beta",
	Description: "Add or remove EVR-Runtime beta testers (global operators only).",
	Options: []*discordgo.ApplicationCommandOption{
		{
			Type:        discordgo.ApplicationCommandOptionString,
			Name:        "action",
			Description: "What to do",
			Required:    true,
			Choices: []*discordgo.ApplicationCommandOptionChoice{
				{Name: "add", Value: "add"},
				{Name: "remove", Value: "remove"},
				{Name: "list", Value: "list"},
			},
		},
		{
			Type:         discordgo.ApplicationCommandOptionString,
			Name:         "player",
			Description:  "Pick a member, or type a username, EVR ID, Discord ID or account ID (add / remove)",
			Required:     false,
			Autocomplete: true,
		},
	},
}

// betaListMax caps the members /beta list prints (one Discord message).
const betaListMax = 50

func (d *DiscordAppBot) handleBetaCommand(ctx context.Context, logger runtime.Logger, s *discordgo.Session, i *discordgo.InteractionCreate, user *discordgo.User, _ *discordgo.Member, _ string, groupID string) error {
	var action, player string
	for _, o := range i.ApplicationCommandData().Options {
		switch o.Name {
		case "action":
			action = o.StringValue()
		case "player":
			player = o.StringValue()
		}
	}

	betaGroupID, err := systemGroupID(ctx, d.db, GroupGlobalBetaTesters)
	if err != nil {
		return editInteractionResponse(s, i, fmt.Sprintf("Beta group unavailable: %v", err))
	}

	if action == "list" {
		members, _, err := d.nk.GroupUsersList(ctx, betaGroupID, betaListMax, nil, "")
		if err != nil {
			return editInteractionResponse(s, i, fmt.Sprintf("Failed to list beta testers: %v", err))
		}
		if len(members) == 0 {
			return editInteractionResponse(s, i, "No beta testers yet.")
		}
		lines := make([]string, 0, len(members))
		for _, m := range members {
			if m.GetState().GetValue() > 2 { // join requests are not members
				continue
			}
			u := m.GetUser()
			line := "`" + EscapeDiscordMarkdown(u.GetUsername()) + "`"
			if discordID := d.cache.UserIDToDiscordID(u.GetId()); discordID != "" {
				line += " <@" + discordID + ">"
			}
			lines = append(lines, line)
		}
		head := fmt.Sprintf("Beta testers (%d):", len(lines))
		if len(members) == betaListMax {
			head = fmt.Sprintf("Beta testers (first %d):", betaListMax)
		}
		return editInteractionResponse(s, i, head+"\n"+strings.Join(lines, "\n"))
	}

	if action != "add" && action != "remove" {
		return editInteractionResponse(s, i, "Action must be add, remove or list.")
	}
	if strings.TrimSpace(player) == "" {
		return editInteractionResponse(s, i, "Pick a player to "+action+".")
	}
	targetUserID, err := d.resolveLockoutTarget(ctx, d.nk, d.db, player)
	if err != nil {
		return editInteractionResponse(s, i, fmt.Sprintf("Failed to find player %q: %v", player, err))
	}
	account, err := d.nk.AccountGetId(ctx, targetUserID)
	if err != nil {
		return editInteractionResponse(s, i, fmt.Sprintf("Failed to get account: %v", err))
	}
	username := EscapeDiscordMarkdown(account.User.Username)
	already, err := CheckSystemGroupMembership(ctx, d.db, targetUserID, GroupGlobalBetaTesters)
	if err != nil {
		return editInteractionResponse(s, i, fmt.Sprintf("Failed to read beta membership: %v", err))
	}

	if action == "add" {
		if already {
			return editInteractionResponse(s, i, fmt.Sprintf("%s is already a beta tester.", username))
		}
		if err := d.nk.GroupUsersAdd(ctx, SystemUserID, betaGroupID, []string{targetUserID}); err != nil {
			return editInteractionResponse(s, i, fmt.Sprintf("Failed to add %s: %v", username, err))
		}
		_, _ = d.LogAuditMessage(ctx, groupID, fmt.Sprintf("<@%s> added `%s` (%s) to the EVR-Runtime beta", user.ID, username, targetUserID), false)
		logger.WithField("user_id", targetUserID).Info("added to the EVR-Runtime beta")
		return editInteractionResponse(s, i, fmt.Sprintf("%s is now a beta tester. They get beta builds from their next game start.", username))
	}

	if !already {
		return editInteractionResponse(s, i, fmt.Sprintf("%s is not a beta tester.", username))
	}
	if err := d.nk.GroupUsersKick(ctx, SystemUserID, betaGroupID, []string{targetUserID}); err != nil {
		return editInteractionResponse(s, i, fmt.Sprintf("Failed to remove %s: %v", username, err))
	}
	_, _ = d.LogAuditMessage(ctx, groupID, fmt.Sprintf("<@%s> removed `%s` (%s) from the EVR-Runtime beta", user.ID, username, targetUserID), false)
	logger.WithField("user_id", targetUserID).Info("removed from the EVR-Runtime beta")
	return editInteractionResponse(s, i, fmt.Sprintf("%s is no longer a beta tester. They get stable builds again from the next stable release newer than the beta they run.", username))
}
