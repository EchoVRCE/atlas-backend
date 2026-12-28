package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// MaxRegionPingMs is the maximum ping (in ms) a non-privileged player
	// can select in the region autocomplete. Regions above this threshold
	// (or with no ping data) are hidden unless the user is an enforcer or
	// global operator.
	MaxRegionPingMs = 90
)

// firstAutocompleteChoices are the choices of a list that Discord takes in one answer, 25: it refuses the whole answer when
// there are more. The others come up when more is typed.
func firstAutocompleteChoices(choices []*discordgo.ApplicationCommandOptionChoice) []*discordgo.ApplicationCommandOptionChoice {
	return choices[:min(len(choices), 25)]
}

// firstEmbedFields are the fields that Discord takes in one embed, and a last one that says how many are left out. It
// refuses the whole message for more than 25 fields or more than 6,000 characters, of which 500 are for the title, the
// description, the footer and that last field.
func firstEmbedFields(fields []*discordgo.MessageEmbedField) []*discordgo.MessageEmbedField {
	const maxFields, maxLength = 25, 6000 - 500
	length := 0
	for i, field := range fields {
		length += len(field.Name) + len(field.Value)
		if length > maxLength || (i == maxFields-1 && len(fields) > maxFields) {
			return append(fields[:i:i], &discordgo.MessageEmbedField{Name: "More", Value: fmt.Sprintf("and %d more", len(fields)-i)})
		}
	}
	return fields
}

type RegionAutocompleteData struct {
	RegionCode string
	Location   string
	Total      int
	Available  int
	MinPing    int
	MaxPing    int
}

func (c RegionAutocompleteData) Description() string {
	if c.MinPing == c.MaxPing {
		return fmt.Sprintf("%s -- %dms [%d/%d]", c.Location, c.MinPing, c.Total-c.Available, c.Total)
	}

	return fmt.Sprintf("%s -- %dms-%dms [%d/%d]", c.Location, c.MinPing, c.MaxPing, c.Total-c.Available, c.Total)
}

// regionView is the one computation behind /create's region autocomplete and
// invite/regions: every region the guild has a game server in, with the caller's
// average RTT to it. HasHistory is false when the caller has no stored RTTs.
type regionView struct {
	HasHistory bool
	All        map[string]*RegionAutocompleteData
}

func regionsFor(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, userID string, groupID string) (regionView, error) {

	latencyHistory := NewLatencyHistory()
	if err := StorableRead(ctx, nk, userID, latencyHistory, false); err != nil && status.Code(err) != codes.NotFound {
		logger.Error("Failed to read latency history", zap.Error(err))
		return regionView{}, err
	}

	rtts := latencyHistory.AverageRTTs(true)

	// Get the available servers
	minSize := 0
	maxSize := 100
	query := fmt.Sprintf("+label.broadcaster.group_ids:/(%s)/ +label.broadcaster.region_codes:default", regexEscapeForBluge(groupID))

	matches, err := nk.MatchList(ctx, MatchListLimit, true, "", &minSize, &maxSize, query)
	if err != nil {
		logger.Error("Failed to list servers", zap.Error(err))
		return regionView{}, err
	}

	regionDatas := make(map[string]*RegionAutocompleteData, len(matches))
	for _, m := range matches {
		label := MatchLabel{}
		if err := json.Unmarshal([]byte(m.GetLabel().GetValue()), &label); err != nil {
			logger.Error("Failed to unmarshal match label", zap.Error(err))
			continue
		}
		if label.GameServer == nil {
			continue
		}
		regionCode := label.GameServer.LocationRegionCode(true, true)
		extIP := label.GameServer.Endpoint.ExternalIP.String()
		c, found := regionDatas[regionCode]
		if !found {
			c = &RegionAutocompleteData{
				RegionCode: regionCode,
				Location:   label.GameServer.Location(true),
				Total:      1,
				Available:  0,
				MinPing:    rtts[extIP],
				MaxPing:    rtts[extIP],
			}
			regionDatas[regionCode] = c
		} else {
			c.Total++
		}

		if label.Mode == evr.ModeUnloaded {
			c.Available++

			if rtts[extIP] < c.MinPing {
				c.MinPing = rtts[extIP]
			}
			if rtts[extIP] > c.MaxPing {
				c.MaxPing = rtts[extIP]
			}
		}

	}

	return regionView{HasHistory: len(rtts) > 0, All: regionDatas}, nil
}

func (d *DiscordAppBot) autocompleteRegions(ctx context.Context, logger runtime.Logger, userID string, groupID string, mode evr.Symbol) ([]*discordgo.ApplicationCommandOptionChoice, error) {

	view, err := regionsFor(ctx, logger, d.nk, userID, groupID)
	if err != nil {
		return nil, err
	}
	regionDatas := view.All

	// Only restrict regions by ping for public arena mode
	restrictPing := mode == evr.ModeArenaPublic
	if restrictPing {
		privileged, err := isRegionPrivileged(ctx, d.db, d.nk, userID, groupID)
		if err != nil {
			logger.Warn("Failed to check region privileges, defaulting to restricted", zap.Error(err))
		}
		if privileged {
			restrictPing = false
		}
	}

	choices := filterAndSortRegionChoices(regionDatas, !restrictPing)
	return choices, nil
}

// isRegionPrivileged returns true if the user is an enforcer in the guild or a global operator,
// granting them access to all regions regardless of ping.
func isRegionPrivileged(ctx context.Context, db *sql.DB, nk runtime.NakamaModule, userID string, groupID string) (bool, error) {
	// Check global operator first
	isGlobalOp, err := CheckSystemGroupMembership(ctx, db, userID, GroupGlobalOperators)
	if err != nil {
		return false, fmt.Errorf("failed to check global operator: %w", err)
	}
	if isGlobalOp {
		return true, nil
	}

	// Check guild enforcer
	gg, err := GuildGroupLoad(ctx, nk, groupID)
	if err != nil {
		return false, fmt.Errorf("failed to load guild group: %w", err)
	}
	return gg.IsEnforcer(userID), nil
}

// GameServerAutocompleteData holds per-server display info for discord autocomplete.
// The external IP is not shown to anybody: a choice's value is its blacklistChoiceID.
type GameServerAutocompleteData struct {
	ExternalIP  string
	Name        string // gameServerDisplayName
	DisplayName string // the name, told apart from the others in the list
	Ping        int
}

func (g GameServerAutocompleteData) Description() string {
	if g.Ping > 0 {
		return fmt.Sprintf("%s -- %dms", g.DisplayName, g.Ping)
	}
	return g.DisplayName
}

// gameServerDisplayName is a server's location, region and operator.
func gameServerDisplayName(server *GameServerPresence, operator string) string {
	// Discord takes 100 characters in a choice; tellServersApart and the ping add to the name.
	const maxLength = 80

	name := server.Location(true)
	region := server.DefaultRegion
	if region == RegionDefault {
		region = ""
	}
	switch {
	case name == "" && region == "":
		name = "Unknown location"
	case name == "":
		name = region
	case region != "":
		name = fmt.Sprintf("%s (%s)", name, region)
	}
	if operator != "" {
		name = fmt.Sprintf("%s [%s]", name, operator)
	}
	if runes := []rune(name); len(runes) > maxLength {
		name = string(runes[:maxLength])
	}
	return name
}

// guildGameServers returns the game servers that host for the group, one for each external IP.
func guildGameServers(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, groupID string) ([]*GameServerAutocompleteData, error) {
	minSize := 0
	maxSize := 100
	query := fmt.Sprintf("+label.broadcaster.group_ids:/(%s)/ +label.broadcaster.region_codes:default", regexEscapeForBluge(groupID))
	matches, err := nk.MatchList(ctx, MatchListLimit, true, "", &minSize, &maxSize, query)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]*GameServerPresence)
	operatorIDs := make([]string, 0)
	for _, m := range matches {
		label := MatchLabel{}
		if err := json.Unmarshal([]byte(m.GetLabel().GetValue()), &label); err != nil {
			continue
		}
		if label.GameServer == nil {
			continue
		}
		extIP := label.GameServer.Endpoint.ExternalIP.String()
		if _, exists := seen[extIP]; exists {
			continue
		}
		seen[extIP] = label.GameServer
		if id := label.GameServer.OperatorID; !id.IsNil() && !slices.Contains(operatorIDs, id.String()) {
			operatorIDs = append(operatorIDs, id.String())
		}
	}

	operators := make(map[string]string, len(operatorIDs))
	if len(operatorIDs) > 0 {
		users, err := nk.UsersGetId(ctx, operatorIDs, nil)
		if err != nil {
			logger.WithField("error", err).Warn("Failed to get the operators of the game servers")
		}
		for _, user := range users {
			operators[user.GetId()] = user.GetUsername()
		}
	}

	names := make(map[string]string, len(seen))
	for extIP, server := range seen {
		names[extIP] = gameServerDisplayName(server, operators[server.OperatorID.String()])
	}
	displayNames := tellServersApart(names)
	servers := make([]*GameServerAutocompleteData, 0, len(seen))
	for extIP, name := range names {
		servers = append(servers, &GameServerAutocompleteData{ExternalIP: extIP, Name: name, DisplayName: displayNames[extIP]})
	}
	return servers, nil
}

// blacklistChoiceID is what the lists of the two blacklist commands submit for a server.
func blacklistChoiceID(extIP string) string {
	return SaltedEndpointID("blacklist-server", extIP)
}

// tellServersApart puts the start of its id behind the name of each server that
// shares it with another. Both maps are by external IP.
func tellServersApart(names map[string]string) map[string]string {
	count := make(map[string]int, len(names))
	for _, name := range names {
		count[name]++
	}
	apart := make(map[string]string, len(names))
	for extIP, name := range names {
		if count[name] > 1 {
			name = fmt.Sprintf("%s #%s", name, blacklistChoiceID(extIP)[:6])
		}
		apart[extIP] = name
	}
	return apart
}

// blacklistedServerNames are the names that the blacklisted servers were stored
// with, told apart, by external IP. A server without a location used to be stored
// with its address for a name.
func blacklistedServerNames(bl *ServerBlacklist) map[string]string {
	names := make(map[string]string, len(bl.Servers))
	for extIP, name := range bl.Servers {
		if name == "" || strings.Contains(name, extIP) {
			name = "Unknown location"
		}
		names[extIP] = name
	}
	return tellServersApart(names)
}

// autocompleteGameServers returns individual game servers for the given group,
// sorted by latency, for use in discord autocomplete fields
func (d *DiscordAppBot) autocompleteGameServers(ctx context.Context, logger runtime.Logger, userID string, groupID string) ([]*discordgo.ApplicationCommandOptionChoice, error) {
	latencyHistory := NewLatencyHistory()
	if err := StorableRead(ctx, d.nk, userID, latencyHistory, false); err != nil && status.Code(err) != codes.NotFound {
		logger.Error("Failed to read latency history", zap.Error(err))
		return nil, err
	}

	rtts := latencyHistory.AverageRTTs(true)

	servers, err := guildGameServers(ctx, logger, d.nk, groupID)
	if err != nil {
		return nil, err
	}
	for _, s := range servers {
		s.Ping = rtts[s.ExternalIP]
	}

	slices.SortFunc(servers, func(a, b *GameServerAutocompleteData) int {
		aHasPing := a.Ping > 0
		bHasPing := b.Ping > 0
		if aHasPing != bHasPing {
			if aHasPing {
				return -1
			}
			return 1
		}
		if a.Ping < b.Ping {
			return -1
		}
		if a.Ping > b.Ping {
			return 1
		}
		return strings.Compare(a.DisplayName, b.DisplayName)
	})

	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, len(servers))
	for _, s := range servers {
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  s.Description(),
			Value: blacklistChoiceID(s.ExternalIP),
		})
	}
	return choices, nil
}

// filterAndSortRegionChoices filters out unavailable regions and sorts by latency.
// When privileged is false, regions with MinPing > MaxRegionPingMs or MinPing == 0
// (no ping data) are excluded.
// Exported for testing.
func filterAndSortRegionChoices(regionDatas map[string]*RegionAutocompleteData, privileged bool) []*discordgo.ApplicationCommandOptionChoice {
	datas := filterAndSortRegions(regionDatas, privileged)
	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, len(datas))
	for _, data := range datas {
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
			Name:  data.Description(),
			Value: data.RegionCode,
		})
	}
	return choices
}

// filterAndSortRegions is the filtering and ordering of filterAndSortRegionChoices
// before it becomes Discord choices; invite/regions lists the same slice.
func filterAndSortRegions(regionDatas map[string]*RegionAutocompleteData, privileged bool) []*RegionAutocompleteData {
	datas := make([]*RegionAutocompleteData, 0, len(regionDatas))

	// Filter out regions with no available servers,
	// and for non-privileged users, regions with high or unknown ping.
	for _, data := range regionDatas {
		if data.Available == 0 {
			continue
		}
		if !privileged && (data.MinPing == 0 || data.MinPing > MaxRegionPingMs) {
			continue
		}
		datas = append(datas, data)
	}

	// Sort by latency (min ping first, then max ping as tiebreaker).
	// Regions with no ping data (MinPing == 0) sort to the end.
	slices.SortFunc(datas, func(a, b *RegionAutocompleteData) int {
		aHasPing := a.MinPing > 0
		bHasPing := b.MinPing > 0

		if aHasPing != bHasPing {
			if aHasPing {
				return -1
			}
			return 1
		}

		if a.MinPing < b.MinPing {
			return -1
		}
		if a.MinPing > b.MinPing {
			return 1
		}

		// Tiebreaker: sort by max ping
		if a.MaxPing < b.MaxPing {
			return -1
		}
		if a.MaxPing > b.MaxPing {
			return 1
		}

		// Equal pings: the map was iterated in random order, so break the tie by
		// code to make the same two regions list in the same order every time.
		return strings.Compare(a.RegionCode, b.RegionCode)
	})

	return datas
}
