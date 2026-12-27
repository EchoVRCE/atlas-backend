package server

// A league's roster worked out from the league's own published records, so that its items need nobody to list players.
//
// <EVR_COSMETICS_DIR>/leagues/<league>.json says where the records are and when the seasons were. Every 30 minutes atlas reads
// them and writes rosters/<league>.json, which the catalogue then takes up (evr_cosmetic_catalog.go).
//
//	player    was in a team when that team completed a match of the season. A forfeit is no match. The records do not say who
//	          of a team was on the disc, so everyone in the team at that moment counts. A substitute is not in the team.
//	finalist  was in the team that lost the season's grand final, on the day of it
//	champion  was in the team that won it
//
// Players are Discord ids and teams are the league's ids throughout. Names are only used to find the two teams of a grand final.
// Records that can't be read, or that would take the items from many players at once, change nothing.

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	leagueSyncEvery    = 30 * time.Minute
	leagueSyncMaxBytes = 32 << 20
)

var (
	leagueSheetPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{20,80}$`)
	leagueSeasonPattern = regexp.MustCompile(`^Season (\d{1,3})$`)
	// The tabs of the EML league database, by their id in the spreadsheet. A copy of the spreadsheet keeps the ids.
	leagueTabs = map[string]string{"TeamPlayer": "58494606", "TeamPlayerHistory": "2077749280", "Match": "268654872"}
	// Match dates are US Eastern; an hour of summer time makes no difference to what they are used for.
	leagueEastern = time.FixedZone("ET", -5*3600)
)

type leagueSeason struct {
	Season   string `json:"season"`
	Start    string `json:"start"`              // the Monday of week 1, 2006-01-02
	Finals   string `json:"finals,omitempty"`   // the day of the grand final
	Champion string `json:"champion,omitempty"` // team names, as in the league's records on that day
	Finalist string `json:"finalist,omitempty"`
	fromSite bool   // the finals are the league site's word, not the config's
}

type leagueConfig struct {
	Sheets []struct { // oldest first; the last one is the live one
		ID     string `json:"id"`
		Frozen bool   `json:"frozen,omitempty"` // an archive: read once and kept
	} `json:"sheets"`
	Settings string         `json:"settings,omitempty"` // the league site's settings.json: seasons and finals that are not listed here
	Seasons  []leagueSeason `json:"seasons"`
}

func parseLeagueConfig(b []byte) (*leagueConfig, error) {
	c := &leagueConfig{}
	if err := strictJSON(b, c); err != nil {
		return nil, err
	}
	if len(c.Sheets) == 0 || len(c.Seasons) == 0 {
		return nil, errors.New("no sheets or no seasons")
	}
	for _, s := range c.Sheets {
		if !leagueSheetPattern.MatchString(s.ID) {
			return nil, fmt.Errorf("%q is not a spreadsheet id", s.ID)
		}
	}
	if c.Settings != "" {
		if u, err := url.Parse(c.Settings); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, errors.New("settings must be an https address")
		}
	}
	for _, s := range c.Seasons {
		if _, err := time.Parse(time.DateOnly, s.Start); err != nil || s.Season == "" {
			return nil, fmt.Errorf("season %q: needs a name and a start like 2026-07-13", s.Season)
		}
		if _, err := time.Parse(time.DateOnly, s.Finals); (s.Champion != "" || s.Finalist != "" || s.Finals != "") && err != nil {
			return nil, fmt.Errorf("season %s: finals must be a day like 2026-11-08", s.Season)
		}
	}
	return c, nil
}

// addSiteSeasons fills in what the config does not say from the league site's settings.json.
func addSiteSeasons(seasons []leagueSeason, b []byte) ([]leagueSeason, map[string]string, error) {
	type season struct {
		Name  string `json:"name"`
		Start string `json:"start"`
	}
	var site struct {
		Season    season   `json:"SEASON"`
		Seasons   []season `json:"DB_SEASONS"`
		Champions []struct {
			Title    string `json:"title"`
			Team     string `json:"team"`
			RunnerUp string `json:"runnerUp"`
		} `json:"CHAMPIONS"`
		Brackets []struct {
			Key  string `json:"key"`
			Name string `json:"name"`
			End  string `json:"end"`
		} `json:"BRACKETS"`
		Aliases map[string]string `json:"TEAM_ALIASES"` // name in the records, lower case -> name on the site
	}
	if err := json.Unmarshal(b, &site); err != nil {
		return seasons, nil, err
	}
	out := slices.Clone(seasons)
	for _, s := range append(site.Seasons, site.Season) {
		m := leagueSeasonPattern.FindStringSubmatch(s.Name)
		if m == nil || slices.ContainsFunc(out, func(o leagueSeason) bool { return o.Season == m[1] }) {
			continue
		}
		if _, err := time.Parse(time.DateOnly, s.Start); err == nil {
			out = append(out, leagueSeason{Season: m[1], Start: s.Start})
		}
	}
	for i := range out {
		if out[i].Champion != "" || out[i].Finalist != "" {
			continue
		}
		title := "Season " + out[i].Season
		for _, c := range site.Champions {
			for _, br := range site.Brackets {
				if _, err := time.Parse(time.DateOnly, br.End); err == nil && c.Title == title && br.Key == "finals" && strings.HasPrefix(br.Name, title+" ") {
					out[i].Finals, out[i].Champion, out[i].Finalist, out[i].fromSite = br.End, c.Team, c.RunnerUp, true
				}
			}
		}
	}
	return out, site.Aliases, nil
}

// leagueTable reads a tab as rows of column name -> value and insists on the columns that are used.
func leagueTable(b []byte, columns ...string) ([]map[string]string, error) {
	r := csv.NewReader(bytes.NewReader(b))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, errors.New("no rows")
	}
	for _, c := range columns {
		if !slices.Contains(rows[0], c) {
			return nil, fmt.Errorf("no column %q", c)
		}
	}
	out := make([]map[string]string, 0, len(rows)-1)
	for _, row := range rows[1:] {
		m := make(map[string]string, len(columns))
		for i, v := range row {
			if i < len(rows[0]) && slices.Contains(columns, rows[0][i]) {
				m[rows[0][i]] = strings.TrimSpace(v)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

type leagueMembership struct {
	team, player string
	names        []string  // the team's, in their time there
	from, to     time.Time // to is zero while they are in the team
	last         time.Time // of the newest history row
}

// leagueRecords: one spreadsheet's tabs, tab name -> CSV.
type leagueRecords map[string][]byte

// buildLeagueRoster works out season -> prestige -> Discord ids. sheets are oldest first. aliases may be nil.
func buildLeagueRoster(seasons []leagueSeason, sheets []leagueRecords, aliases map[string]string, warn func(string)) (map[string]map[string][]string, error) {
	seasons = slices.Clone(seasons)
	sort.Slice(seasons, func(i, j int) bool { return seasons[i].Start < seasons[j].Start })
	starts := make([]time.Time, len(seasons))
	for i, s := range seasons {
		var err error
		if starts[i], err = time.ParseInLocation(time.DateOnly, s.Start, leagueEastern); err != nil {
			return nil, err
		}
	}
	seasonAt := func(t time.Time) int {
		at := -1
		for i := range starts {
			if !starts[i].After(t) {
				at = i
			}
		}
		return at
	}

	members, matches := map[string]*leagueMembership{}, map[string]map[string]string{}
	var live map[string]bool // memberships of today, from the newest sheet
	for _, sheet := range sheets {
		history, err := leagueTable(sheet["TeamPlayerHistory"], "history_created_at", "history_operation", "record_id", "created_at", "team_id", "player_id", "vw_team")
		if err != nil {
			return nil, fmt.Errorf("TeamPlayerHistory: %w", err)
		}
		today, err := leagueTable(sheet["TeamPlayer"], "record_id", "created_at", "team_id", "player_id", "vw_team")
		if err != nil {
			return nil, fmt.Errorf("TeamPlayer: %w", err)
		}
		live = map[string]bool{}
		for _, r := range today {
			live[r["record_id"]] = true
		}
		for _, r := range append(history, today...) {
			from, err := time.Parse(time.RFC3339Nano, r["created_at"])
			at, atErr := time.Parse(time.RFC3339Nano, r["history_created_at"])
			m := members[r["record_id"]]
			if m == nil {
				if err != nil || r["record_id"] == "" || r["team_id"] == "" || !rosterIDPattern.MatchString(r["player_id"]) {
					continue
				}
				m = &leagueMembership{team: r["team_id"], player: r["player_id"], from: from}
				members[r["record_id"]] = m
			}
			if name := strings.ToLower(r["vw_team"]); name != "" && !slices.Contains(m.names, name) {
				m.names = append(m.names, name)
			}
			// A team deleted by mistake is put back with the same records: the newest row says whether it ended.
			if atErr == nil && !at.Before(m.last) {
				m.last, m.to = at, time.Time{}
				if strings.Contains(r["history_operation"], "DELETE") {
					m.to = at
				}
			}
		}
		rows, err := leagueTable(sheet["Match"], "record_id", "created_at", "match_timestamp", "match_date", "team_a_id", "team_b_id", "outcome", "match_status")
		if err != nil {
			return nil, fmt.Errorf("Match: %w", err)
		}
		for _, r := range rows {
			matches[r["record_id"]] = r
		}
	}
	// A few of 2024 have no end on record though they are over: until the player's next team, the end of that season at most.
	for id, m := range members {
		if !m.to.IsZero() || live[id] {
			continue
		}
		m.to = m.from
		if at := max(seasonAt(m.from), 0) + 1; at < len(starts) { // joined ahead of the first season: that one
			m.to = starts[at]
		}
		for _, o := range members {
			if o.player == m.player && o.from.After(m.from) && o.from.Before(m.to) {
				m.to = o.from
			}
		}
	}

	byTeam := map[string][]*leagueMembership{}
	for _, m := range members {
		byTeam[m.team] = append(byTeam[m.team], m)
	}
	in := func(m *leagueMembership, t time.Time) bool {
		return !m.from.After(t) && (m.to.IsZero() || !m.to.Before(t))
	}
	got := map[string]map[string]map[string]bool{}
	add := func(season, prestige, player string) {
		if got[season] == nil {
			got[season] = map[string]map[string]bool{}
		}
		if got[season][prestige] == nil {
			got[season][prestige] = map[string]bool{}
		}
		got[season][prestige][player] = true
	}
	for _, r := range matches {
		if r["match_status"] != "Completed" || (r["outcome"] != "Win" && r["outcome"] != "Loss") || r["team_a_id"] == r["team_b_id"] {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, r["match_timestamp"])
		if err != nil {
			continue
		}
		// A few have a mistyped time or date; the one next to when the match was entered is right.
		day, dayErr := time.ParseInLocation("01/02/2006", r["match_date"], leagueEastern)
		entered, enteredErr := time.Parse(time.RFC3339Nano, r["created_at"])
		if day = day.Add(21 * time.Hour); dayErr == nil && enteredErr == nil && day.Sub(t).Abs() > 48*time.Hour && day.Sub(entered).Abs() < t.Sub(entered).Abs() {
			t = day
		}
		at := seasonAt(t)
		if at < 0 {
			continue
		}
		for _, team := range []string{r["team_a_id"], r["team_b_id"]} {
			for _, m := range byTeam[team] {
				if in(m, t) {
					add(seasons[at].Season, "player", m.player)
				}
			}
		}
	}
	for _, s := range seasons {
		for prestige, team := range map[string]string{"champion": s.Champion, "finalist": s.Finalist} {
			if team == "" {
				continue
			}
			day, err := time.ParseInLocation(time.DateOnly, s.Finals, leagueEastern)
			if err != nil {
				return nil, fmt.Errorf("season %s: no day of the finals", s.Season)
			}
			day = day.Add(18 * time.Hour)
			teams := map[string]bool{}
			for _, m := range members {
				for _, name := range m.names {
					if in(m, day) && (strings.EqualFold(name, team) || strings.EqualFold(aliases[name], team)) {
						teams[m.team] = true
					}
				}
			}
			if len(teams) != 1 && s.fromSite {
				warn(fmt.Sprintf("season %s: %d teams called %q on %s; put the finals into the league's file", s.Season, len(teams), team, s.Finals))
				continue
			}
			if len(teams) != 1 {
				return nil, fmt.Errorf("season %s: %d teams called %q on %s, not one", s.Season, len(teams), team, s.Finals)
			}
			for id := range teams {
				for _, m := range byTeam[id] {
					if in(m, day) {
						add(s.Season, prestige, m.player)
					}
				}
			}
		}
	}
	out := map[string]map[string][]string{}
	for season, groups := range got {
		out[season] = map[string][]string{}
		for prestige, ids := range groups {
			for id := range ids {
				out[season][prestige] = append(out[season][prestige], id)
			}
			slices.Sort(out[season][prestige])
		}
	}
	return out, nil
}

// leagueLosses: how many of the old roster's entries the new one lacks.
func leagueLosses(old, now map[string]map[string][]string) (lost, had int) {
	for season, groups := range old {
		for prestige, ids := range groups {
			for _, id := range ids {
				had++
				if _, ok := slices.BinarySearch(now[season][prestige], id); !ok {
					lost++
				}
			}
		}
	}
	return lost, had
}

// ---- keeping it up to date ----

type leagueSync struct {
	dir    string
	sheets string // where the spreadsheets are; a test has its own
	client *http.Client
	logger runtime.Logger
}

func newLeagueSync(dir string, logger runtime.Logger) *leagueSync {
	return &leagueSync{dir: dir, sheets: "https://docs.google.com/spreadsheets/d/", client: &http.Client{Timeout: time.Minute}, logger: logger}
}

func (l *leagueSync) get(ctx context.Context, from string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, leagueSyncMaxBytes+1))
	if err == nil && len(b) > leagueSyncMaxBytes {
		err = errors.New("too large")
	}
	return b, err
}

func writeCatalogFile(file string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(file+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(file+".tmp", file)
}

// one brings rosters/<league>.json up to date.
func (l *leagueSync) one(ctx context.Context, league string) error {
	b, err := os.ReadFile(filepath.Join(l.dir, "leagues", league+".json"))
	if err != nil {
		return err
	}
	c, err := parseLeagueConfig(b)
	if err != nil {
		return err
	}
	seasons, aliases := c.Seasons, map[string]string(nil)
	if c.Settings != "" { // without it the seasons listed here still work
		b, err := l.get(ctx, c.Settings)
		if err == nil {
			seasons, aliases, err = addSiteSeasons(c.Seasons, b)
		}
		if err != nil {
			l.logger.WithFields(map[string]any{"league": league, "error": err}).Warn("league roster: the league site's seasons were not read")
		}
	}
	sheets := make([]leagueRecords, 0, len(c.Sheets))
	for _, s := range c.Sheets {
		records := leagueRecords{}
		for tab, gid := range leagueTabs {
			kept := filepath.Join(l.dir, "leagues", league, s.ID+"-"+tab+".csv")
			if s.Frozen {
				if b, err := os.ReadFile(kept); err == nil {
					records[tab] = b
					continue
				}
			}
			b, err := l.get(ctx, l.sheets+s.ID+"/export?format=csv&gid="+gid)
			if err == nil {
				_, err = leagueTable(b, "record_id")
			}
			if err != nil {
				return fmt.Errorf("%s: %w", tab, err)
			}
			if s.Frozen {
				if err := writeCatalogFile(kept, b); err != nil {
					return err
				}
			}
			records[tab] = b
		}
		sheets = append(sheets, records)
	}
	next, err := buildLeagueRoster(seasons, sheets, aliases, func(s string) {
		l.logger.WithFields(map[string]any{"league": league, "problem": s}).Warn("league roster: a grand final was left out")
	})
	if err != nil {
		return err
	}
	file := filepath.Join(l.dir, "rosters", league+".json")
	if b, err := os.ReadFile(file); err == nil {
		var old map[string]map[string][]string
		if json.Unmarshal(b, &old) == nil {
			if lost, had := leagueLosses(old, next); lost > 10 && lost*50 > had {
				return fmt.Errorf("the records would take %d of %d entries away; delete %s if that is right", lost, had, file)
			}
		}
	}
	if b, err = json.MarshalIndent(next, "", " "); err != nil {
		return err
	}
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, b) {
		return nil
	}
	if err := writeCatalogFile(file, b); err != nil {
		return err
	}
	fields := map[string]any{"league": league}
	for season, groups := range next {
		fields["season_"+season] = len(groups["player"])
	}
	l.logger.WithFields(fields).Info("league roster updated")
	return nil
}

func (l *leagueSync) all(ctx context.Context) {
	found, _ := filepath.Glob(filepath.Join(l.dir, "leagues", "*.json"))
	for _, f := range found {
		league := strings.TrimSuffix(filepath.Base(f), ".json")
		if !catalogLeaguePattern.MatchString(league) {
			continue
		}
		if err := l.one(ctx, league); err != nil {
			l.logger.WithFields(map[string]any{"league": league, "error": err}).Error("league roster not updated; the last one stays")
		}
	}
}

func (l *leagueSync) run(ctx context.Context) {
	t := time.NewTicker(leagueSyncEvery)
	defer t.Stop()
	for {
		l.all(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
