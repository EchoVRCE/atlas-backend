package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	// accountSearchMaxResults is the most players one account/search suggests, whatever limit it asks for. It is also
	// the most player records a search reads from the database.
	accountSearchMaxResults = 10

	// The shortest and longest text account/search takes, in characters. A shorter one matches too many players to be
	// of use, and the cost of a search grows with its length; no Discord username is longer.
	accountSearchMinLen = 3
	accountSearchMaxLen = 32
)

// displayNameContainsSearch finds up to limit players with a name that contains the text, which is lowercase: their
// username, or a display name the index still holds (compile). A player is in the answer once, with the best name that
// matches. Exact names come first, then names that start with the text, then the players whose names changed last.
func displayNameContainsSearch(ctx context.Context, nk runtime.NakamaModule, text string, limit int) ([]DisplayNameMatchItem, error) {
	pattern := regexEscapeForBluge(text)
	query := fmt.Sprintf(`+value.cache:/.*%[1]s.*/ value.cache:/%[1]s.*/^2 value.cache:/%[1]s/^10`, pattern)
	// One page only: every player the index returns has a match, so there is nothing to gain from the next.
	objs, _, err := nk.StorageIndexList(ctx, SystemUserID, DisplayNameHistoryCacheIndex, query, limit, []string{"-_score", "-update_time"}, "")
	if err != nil {
		return nil, fmt.Errorf("error listing display name history: %w", err)
	}

	results := make([]DisplayNameMatchItem, 0, len(objs.GetObjects()))
	for _, obj := range objs.GetObjects() {
		history := &DisplayNameHistory{}
		if err := json.Unmarshal([]byte(obj.Value), history); err != nil {
			return nil, fmt.Errorf("error unmarshalling display name history: %w", err)
		}
		if item, ok := bestNameMatch(history, text); ok {
			item.UserID = obj.UserId
			results = append(results, item)
		}
	}
	slices.SortStableFunc(results, func(a, b DisplayNameMatchItem) int {
		return cmp.Or(
			cmp.Compare(nameMatchRank(b, text), nameMatchRank(a, text)),
			b.UpdatedAt.Compare(a.UpdatedAt),
			cmp.Compare(a.UserID, b.UserID),
		)
	})
	return results, nil
}

// nameMatchRank is how well a player's display name or username matches: 3 exact, 2 at the start, 1 inside, 0 not.
func nameMatchRank(item DisplayNameMatchItem, text string) int {
	return max(textMatchRank(item.DisplayName, text), textMatchRank(item.Username, text))
}

func textMatchRank(name, text string) int {
	name = strings.ToLower(name)
	switch {
	case name == text:
		return 3
	case strings.HasPrefix(name, text):
		return 2
	case strings.Contains(name, text):
		return 1
	}
	return 0
}

// bestNameMatch is the player's display name that matches best, the latest of equals. A player who matches by username
// alone is shown with their latest display name.
func bestNameMatch(history *DisplayNameHistory, text string) (DisplayNameMatchItem, bool) {
	best := DisplayNameMatchItem{Username: history.Username}
	latest := best
	bestRank := 0
	consider := func(name, groupID string, updatedAt time.Time) {
		if name == "" {
			return
		}
		item := DisplayNameMatchItem{DisplayName: name, Username: history.Username, GroupID: groupID, UpdatedAt: updatedAt}
		if latest.DisplayName == "" || updatedAt.After(latest.UpdatedAt) {
			latest = item
		}
		rank := textMatchRank(name, text)
		if rank > bestRank || rank > 0 && rank == bestRank && updatedAt.After(best.UpdatedAt) {
			best, bestRank = item, rank
		}
	}
	for groupID, names := range history.Histories {
		for name, updatedAt := range names {
			consider(name, groupID, updatedAt)
		}
	}
	for _, name := range slices.Concat(history.InGameNames, history.Reserved) {
		consider(name, "", history.LastUsed[name])
	}
	if bestRank > 0 {
		return best, true
	}
	if textMatchRank(history.Username, text) == 0 {
		return DisplayNameMatchItem{}, false
	}
	if latest.DisplayName == "" {
		latest.DisplayName = history.Username
	}
	return latest, true
}

// canSearchAccounts reports whether the caller may search for players by part of a name: global operators, and the
// auditors and enforcers of a guild, as for a wildcard in the bot's /search.
func canSearchAccounts(ctx context.Context, nk runtime.NakamaModule, callerID string) (bool, error) {
	var registry *GuildGroupRegistry // holds the guilds in memory; without it they are read from the database
	if appBot := globalAppBot.Load(); appBot != nil {
		registry = appBot.guildGroupRegistry
	}
	guilds, err := GuildUserGroupsList(ctx, nk, registry, callerID)
	if err != nil {
		return false, err
	}
	for _, gg := range guilds {
		if gg.IsAuditor(callerID) || gg.IsEnforcer(callerID) {
			return true, nil
		}
	}
	return false, nil
}
