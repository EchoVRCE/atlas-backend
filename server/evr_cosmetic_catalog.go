package server

// Cosmetics that EVR-Runtime's CDN packs add to the game, and who owns them, without a new Atlas build or a restart.
//
// Folder: runtime env EVR_COSMETICS_DIR, else "cosmetics" in atlas's working directory. Read again when a file changes
// (checked every 30 s); players in game then get their profile again.
//
//	items.json          {"items": [{"name", "display_name", "description", "kind", "rarity", "icon", "unlock"}]}
//	rosters/<id>.json   {"<season>": {"player": ["<Discord id>"], "finalist": [...], "champion": [...]}}
//	                    atlas writes the ones that leagues/<id>.json describes (evr_cosmetic_league.go)
//	rosters/<id>.manual.json   the same by hand, on top of it: people it missed, and "removed": those who must not have it
//	icons/<icon>.png    the asset site's icon of an item, optional
//
// Runtime env EVR_COSMETICS_URL (https): an items.json published next to the packs, asked every 5 minutes and kept as
// items.cdn.json for a start without it. An item in both is the folder's. Rosters are never taken from there: they
// are Discord ids, and who may own a league's items is not the CDN's to say.
//
// An item's unlock:
//
//	{"everyone": true}                                               every player owns it
//	{"league": "eml", "season": "1", "prestige": "champion"}         that season's roster. A champion also owns the
//	                                                                 finalist's and the player's items, a finalist the player's
//	none                                                             given by hand on the asset site
//
// Ownership is worked out from the player's linked Discord account whenever their profile is built, never written to the
// wallet: off the roster, off the item. An item of the game's own is refused, so this list can't open those. A file that
// does not hold is refused whole and the last good one stays.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	cosmeticCatalogDirEnv   = "EVR_COSMETICS_DIR"
	cosmeticCatalogURLEnv   = "EVR_COSMETICS_URL"
	cosmeticCatalogMaxBytes = 4 << 20
	cosmeticCatalogFiles    = 30 * time.Second
	cosmeticCatalogRemote   = 5 * time.Minute
)

var (
	catalogNamePattern   = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)
	catalogLeaguePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	catalogIconPattern   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	rosterIDPattern      = regexp.MustCompile(`^[0-9]{15,21}$`)
	leaguePrestiges      = []string{"player", "finalist", "champion"} // lowest first
)

const (
	leagueRemoved     = "removed" // in a roster: this player gets none of the season's items, whatever else says so
	leagueRemovedRank = 1 << 10
)

type catalogUnlock struct {
	Everyone bool   `json:"everyone,omitempty"`
	League   string `json:"league,omitempty"`
	Season   string `json:"season,omitempty"`
	Prestige string `json:"prestige,omitempty"`
}

type catalogItem struct {
	Name        string         `json:"name"`
	DisplayName string         `json:"display_name"`
	Description string         `json:"description,omitempty"`
	Kind        string         `json:"kind"`
	Rarity      string         `json:"rarity"`
	Icon        string         `json:"icon,omitempty"`
	Unlock      *catalogUnlock `json:"unlock,omitempty"`
}

// leagueRoster: season -> Discord id -> index in leaguePrestiges.
type leagueRoster map[string]map[string]int

// cosmeticCatalog is never changed once built: a reload swaps in a new one.
type cosmeticCatalog struct {
	items   []catalogItem
	rosters map[string]leagueRoster
}

var activeCosmeticCatalog atomic.Pointer[cosmeticCatalog]

func strictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields() // a misspelled unlock must not become "no rule"
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("something follows the JSON")
	}
	return nil
}

func parseCatalogItems(b []byte) ([]catalogItem, error) {
	var doc struct {
		Items []catalogItem `json:"items"`
	}
	if err := strictJSON(b, &doc); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, it := range doc.Items {
		u := it.Unlock
		switch {
		case !catalogNamePattern.MatchString(it.Name) || seen[it.Name]:
			return nil, fmt.Errorf("item name %q: not 1-63 of a-z 0-9 _, or listed twice", it.Name)
		case allCosmetics["arena"][it.Name] || allCosmetics["combat"][it.Name]:
			return nil, fmt.Errorf("%s is the game's own item", it.Name)
		case it.Kind == "" || !slices.Contains(assetRarities, it.Rarity):
			return nil, fmt.Errorf("%s: no kind, or an unknown rarity", it.Name)
		case it.Icon != "" && !catalogIconPattern.MatchString(it.Icon):
			return nil, fmt.Errorf("%s: icon is 16 lowercase hex", it.Name)
		case u != nil && u.Everyone && *u != (catalogUnlock{Everyone: true}):
			return nil, fmt.Errorf("%s: unlock is everyone or a league, not both", it.Name)
		case u != nil && !u.Everyone && (!catalogLeaguePattern.MatchString(u.League) || u.Season == "" || !slices.Contains(leaguePrestiges, u.Prestige)):
			return nil, fmt.Errorf("%s: a league unlock needs league, season and prestige (%s)", it.Name, strings.Join(leaguePrestiges, ", "))
		}
		seen[it.Name] = true
	}
	return doc.Items, nil
}

func parseLeagueRoster(b []byte) (leagueRoster, error) {
	var doc map[string]map[string][]string
	if err := strictJSON(b, &doc); err != nil {
		return nil, err
	}
	out := leagueRoster{}
	for season, groups := range doc {
		out[season] = map[string]int{}
		for prestige, ids := range groups {
			rank := slices.Index(leaguePrestiges, prestige)
			if prestige == leagueRemoved {
				rank = leagueRemovedRank
			} else if rank < 0 {
				return nil, fmt.Errorf("season %s: %q is not one of %s", season, prestige, strings.Join(leaguePrestiges, ", "))
			}
			for _, id := range ids {
				if !rosterIDPattern.MatchString(id) {
					return nil, fmt.Errorf("season %s, %s: %q is not a Discord id", season, prestige, id)
				}
				if had, ok := out[season][id]; !ok || rank > had {
					out[season][id] = rank
				}
			}
		}
	}
	return out, nil
}

func (c *cosmeticCatalog) owns(u *catalogUnlock, discordID string) bool {
	switch {
	case u == nil:
		return false
	case u.Everyone:
		return true
	case discordID == "":
		return false
	}
	rank, ok := c.rosters[u.League][u.Season][discordID]
	return ok && rank != leagueRemovedRank && rank >= slices.Index(leaguePrestiges, u.Prestige)
}

// addCatalogCosmetics adds the catalogue's items that the player with this Discord account owns, in both modes.
func addCatalogCosmetics(cosmetics map[string]map[string]bool, discordID string, enableAll bool) {
	c := activeCosmeticCatalog.Load()
	if c == nil {
		return
	}
	for _, it := range c.items {
		if !enableAll && !c.owns(it.Unlock, discordID) {
			continue
		}
		for _, mode := range []string{"arena", "combat"} {
			if cosmetics[mode] == nil {
				cosmetics[mode] = map[string]bool{}
			}
			cosmetics[mode][it.Name] = true
		}
	}
}

// catalogStockItems: the catalogue as the asset site's "All cosmetics" tab lists it.
func catalogStockItems() []stockItem {
	c := activeCosmeticCatalog.Load()
	if c == nil {
		return nil
	}
	out := make([]stockItem, 0, len(c.items))
	for _, it := range c.items {
		s := stockItem{Name: it.Name, DisplayName: it.DisplayName, Description: it.Description, Kind: it.Kind, Rarity: it.Rarity, Icon: it.Icon}
		if s.DisplayName == "" {
			s.DisplayName = it.Name
		}
		switch {
		case it.Unlock == nil:
			s.Grantable = true
		case it.Unlock.Everyone:
			s.Default, s.Why = true, "every player has it"
		default:
			s.Why = strings.ToUpper(it.Unlock.League) + " results grant it"
		}
		out = append(out, s)
	}
	return out
}

// ---- reading it ----

type cosmeticCatalogLoader struct {
	dir, url string
	client   *http.Client
	logger   runtime.Logger
	changed  func()            // after a new catalogue took over
	good     map[string]any    // file -> its last good content
	seen     map[string][]byte // file -> the bytes last read
	etag     string
	asked    time.Time
}

func newCosmeticCatalogLoader(dir, remote string, logger runtime.Logger, changed func()) (*cosmeticCatalogLoader, error) {
	if remote != "" {
		if u, err := url.Parse(remote); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, errors.New(cosmeticCatalogURLEnv + " must be an https address")
		}
	}
	return &cosmeticCatalogLoader{dir: dir, url: remote, logger: logger, changed: changed, client: &http.Client{Timeout: 20 * time.Second},
		good: map[string]any{}, seen: map[string][]byte{}}, nil
}

// read parses a file when its bytes changed. A missing file is an empty one; a bad one keeps the last good content.
func (l *cosmeticCatalogLoader) read(file string, parse func([]byte) (any, error)) (changed bool) {
	b, err := os.ReadFile(filepath.Join(l.dir, file))
	if errors.Is(err, fs.ErrNotExist) {
		_, had := l.good[file]
		delete(l.good, file)
		delete(l.seen, file)
		return had
	}
	if err != nil {
		l.logger.WithFields(map[string]any{"file": file, "error": err}).Warn("cosmetics catalogue: not read; the last good one stays")
		return false
	}
	if old, ok := l.seen[file]; ok && bytes.Equal(old, b) {
		return false
	}
	l.seen[file] = b
	v, err := parse(b)
	if err != nil {
		l.logger.WithFields(map[string]any{"file": file, "error": err}).Error("cosmetics catalogue: file refused; the last good one stays")
		return false
	}
	l.good[file] = v
	return true
}

// fetch asks for the published items.json. A good one becomes items.cdn.json, which reload then reads.
func (l *cosmeticCatalogLoader) fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return err
	}
	if l.etag != "" {
		req.Header.Set("If-None-Match", l.etag)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, cosmeticCatalogMaxBytes+1))
	if err != nil {
		return err
	}
	if len(b) > cosmeticCatalogMaxBytes {
		return errors.New("larger than an items.json can be")
	}
	if _, err := parseCatalogItems(b); err != nil {
		return err
	}
	if err := os.MkdirAll(l.dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(l.dir, "items.cdn.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(l.dir, "items.cdn.json")); err != nil {
		return err
	}
	l.etag = resp.Header.Get("ETag")
	return nil
}

// reload takes over what changed. True when players may own other items now.
func (l *cosmeticCatalogLoader) reload(ctx context.Context, now time.Time) bool {
	if l.url != "" && now.Sub(l.asked) >= cosmeticCatalogRemote {
		l.asked = now
		if err := l.fetch(ctx); err != nil {
			l.logger.WithField("error", err).Warn("cosmetics catalogue: the published items.json was not taken; the last good one stays")
		}
	}
	items := func(b []byte) (any, error) { v, err := parseCatalogItems(b); return v, err }
	changed := l.read("items.json", items)
	changed = l.read("items.cdn.json", items) || changed
	files := map[string]bool{}
	found, _ := filepath.Glob(filepath.Join(l.dir, "rosters", "*.json"))
	for _, f := range found {
		if catalogLeaguePattern.MatchString(strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".json"), ".manual")) {
			files["rosters/"+filepath.Base(f)] = true
		}
	}
	for f := range l.good {
		if strings.HasPrefix(f, "rosters/") {
			files[f] = true // one that was taken away
		}
	}
	for f := range files {
		changed = l.read(f, func(b []byte) (any, error) { v, err := parseLeagueRoster(b); return v, err }) || changed
	}
	if !changed {
		return false
	}
	next, have := &cosmeticCatalog{rosters: map[string]leagueRoster{}}, map[string]bool{}
	for _, f := range []string{"items.json", "items.cdn.json"} {
		list, _ := l.good[f].([]catalogItem)
		for _, it := range list {
			if !have[it.Name] {
				have[it.Name] = true
				next.items = append(next.items, it)
			}
		}
	}
	for f, v := range l.good {
		if r, ok := v.(leagueRoster); ok {
			league := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".json"), ".manual")
			if next.rosters[league] == nil {
				next.rosters[league] = leagueRoster{}
			}
			for season, ids := range r {
				if next.rosters[league][season] == nil {
					next.rosters[league][season] = map[string]int{}
				}
				for id, rank := range ids {
					if had, ok := next.rosters[league][season][id]; !ok || rank > had {
						next.rosters[league][season][id] = rank
					}
				}
			}
		}
	}
	activeCosmeticCatalog.Store(next)
	l.logger.WithFields(map[string]any{"items": len(next.items), "rosters": len(next.rosters)}).Info("cosmetics catalogue loaded")
	return true
}

func (l *cosmeticCatalogLoader) run(ctx context.Context) {
	t := time.NewTicker(cosmeticCatalogFiles)
	defer t.Stop()
	if l.reload(ctx, time.Now()) && l.changed != nil {
		l.changed()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if l.reload(ctx, now) && l.changed != nil {
				l.changed()
			}
		}
	}
}

// startCosmeticCatalog loads the catalogue and keeps it fresh for as long as atlas runs.
func startCosmeticCatalog(ctx context.Context, vars map[string]string, logger runtime.Logger, changed func()) (string, error) {
	dir := vars[cosmeticCatalogDirEnv]
	if dir == "" {
		dir = "cosmetics"
	}
	l, err := newCosmeticCatalogLoader(dir, vars[cosmeticCatalogURLEnv], logger, changed)
	if err != nil {
		return dir, err
	}
	remote := l.url
	l.url = "" // the folder now, the published list in the background: a slow CDN does not hold up the start
	l.reload(ctx, time.Now())
	l.url = remote
	go l.run(ctx)
	go newLeagueSync(dir, logger).run(ctx)
	return dir, nil
}
