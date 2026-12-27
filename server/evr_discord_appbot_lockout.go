package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// /lockout's "player" option is text with member autocomplete: the list shows the guild's members as the user
// picker of /kick-player does (picking one puts their Discord ID in the field), and anything typed is still taken
// as a username, EVR ID, Discord ID or mention, or account ID.

type lockoutTargetKind int

const (
	lockoutTargetUsername lockoutTargetKind = iota
	lockoutTargetUserID
	lockoutTargetDiscordID
	lockoutTargetEvrID
)

// classifyLockoutTarget reads what kind of identifier was typed or picked, and its normalized value.
func classifyLockoutTarget(s string) (lockoutTargetKind, string) {
	s = strings.TrimSpace(s)
	// A pasted mention: <@123> or <@!123>.
	if strings.HasPrefix(s, "<@") && strings.HasSuffix(s, ">") {
		s = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(s, "<@"), ">"), "!")
	}
	if _, err := uuid.FromString(s); err == nil {
		return lockoutTargetUserID, s
	}
	if len(s) >= 15 && len(s) <= 20 && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 {
		return lockoutTargetDiscordID, s
	}
	if strings.Contains(s, "-") {
		if id, err := evr.ParseEvrId(strings.ToUpper(s)); err == nil && id.NotNil() {
			return lockoutTargetEvrID, id.Token()
		}
	}
	return lockoutTargetUsername, s
}

// resolveLockoutTarget turns the "player" option into an account ID.
func (d *DiscordAppBot) resolveLockoutTarget(ctx context.Context, nk runtime.NakamaModule, db *sql.DB, input string) (string, error) {
	kind, v := classifyLockoutTarget(input)
	if v == "" {
		return "", errors.New("no player given")
	}
	switch kind {
	case lockoutTargetUserID:
		return v, nil
	case lockoutTargetDiscordID:
		if id := d.cache.DiscordIDToUserID(v); id != "" {
			return id, nil
		}
		return "", fmt.Errorf("no account is linked to Discord user %s", v)
	case lockoutTargetEvrID:
		id, err := GetUserIDByDeviceID(ctx, db, v)
		if err != nil || id == "" {
			return "", fmt.Errorf("no account has EVR ID %s", v)
		}
		return id, nil
	default:
		users, err := nk.UsersGetUsername(ctx, []string{v})
		if err != nil || len(users) == 0 {
			return "", fmt.Errorf("no account has username %s", v)
		}
		return users[0].Id, nil
	}
}

// lockoutMemberChoices lists up to 25 guild members whose name starts with `typed` (any 25 when nothing is
// typed yet) as autocomplete choices, valued by Discord ID.
func lockoutMemberChoices(s *discordgo.Session, guildID, typed string) []*discordgo.ApplicationCommandOptionChoice {
	if guildID == "" {
		return nil
	}
	var (
		members []*discordgo.Member
		err     error
	)
	if typed = strings.TrimSpace(typed); typed == "" {
		members, err = s.GuildMembers(guildID, "", 25)
	} else {
		members, err = s.GuildMembersSearch(guildID, typed, 25)
	}
	if err != nil {
		return nil
	}
	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, len(members))
	for _, m := range members {
		if m == nil || m.User == nil || m.User.Bot {
			continue
		}
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  lockoutChoiceName(m),
			Value: m.User.ID,
		})
	}
	return choices
}

// lockoutChoiceName is "Nickname (@username)", or "@username" alone, cut to Discord's 100 characters.
func lockoutChoiceName(m *discordgo.Member) string {
	name := "@" + m.User.Username
	shown := m.Nick
	if shown == "" {
		shown = m.User.GlobalName
	}
	if shown != "" && !strings.EqualFold(shown, m.User.Username) {
		name = shown + " (" + name + ")"
	}
	if r := []rune(name); len(r) > 100 {
		name = string(r[:100])
	}
	return name
}
