package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

const (
	emlChampion = "100000000000000001"
	emlFinalist = "100000000000000002"
	emlPlayer   = "100000000000000003"
	emlNobody   = "100000000000000004"

	emlItems = `{"items": [
		{"name": "rwd_tag_eml_s1", "display_name": "EML S1", "kind": "tag", "rarity": "superb", "unlock": {"league": "eml", "season": "1", "prestige": "player"}},
		{"name": "rwd_tag_eml_s1_finalist", "display_name": "EML S1 Finals", "kind": "tag", "rarity": "superb", "unlock": {"league": "eml", "season": "1", "prestige": "finalist"}},
		{"name": "rwd_tag_eml_s1_champion", "display_name": "EML S1 Champ", "kind": "tag", "rarity": "superb", "unlock": {"league": "eml", "season": "1", "prestige": "champion"}},
		{"name": "rwd_tag_eml_s2", "display_name": "EML S2", "kind": "tag", "rarity": "superb", "unlock": {"league": "eml", "season": "2", "prestige": "player"}},
		{"name": "rwd_tag_free", "kind": "tag", "rarity": "common", "unlock": {"everyone": true}},
		{"name": "rwd_tag_byhand", "kind": "tag", "rarity": "common"}]}`
	emlRoster = `{"1": {"player": ["` + emlPlayer + `", "` + emlChampion + `"], "finalist": ["` + emlFinalist + `"], "champion": ["` + emlChampion + `"]}}`
)

func catalogForTest(t *testing.T, remote string) (*cosmeticCatalogLoader, func(file, text string)) {
	t.Helper()
	activeCosmeticCatalog.Store(nil)
	t.Cleanup(func() { activeCosmeticCatalog.Store(nil) })
	dir := t.TempDir()
	l, err := newCosmeticCatalogLoader(dir, remote, NewRuntimeGoLogger(NewConsoleLogger(os.Stdout, false)), nil)
	if err != nil {
		t.Fatal(err)
	}
	return l, func(file, text string) {
		p := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func catalogPlayer(discordID, wallet string) *EVRProfile {
	return &EVRProfile{account: &api.Account{User: &api.User{}, CustomId: discordID, Wallet: wallet}}
}

// ownedOf: which of the catalogue's items this player owns, as their profile says it.
func ownedOf(t *testing.T, discordID string) string {
	t.Helper()
	owned, err := profileOwnedCosmetics(catalogPlayer(discordID, "{}"))
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, n := range []string{"rwd_tag_eml_s1", "rwd_tag_eml_s1_finalist", "rwd_tag_eml_s1_champion", "rwd_tag_eml_s2", "rwd_tag_free", "rwd_tag_byhand"} {
		if owned["arena"][n] != owned["combat"][n] {
			t.Errorf("%s: arena and combat differ", n)
		}
		if owned["arena"][n] {
			out = append(out, strings.TrimPrefix(n, "rwd_tag_"))
		}
	}
	return strings.Join(out, " ")
}

func TestCosmeticCatalog_OnlyTheRosterOwnsLeagueItems(t *testing.T) {
	l, write := catalogForTest(t, "")
	write("items.json", emlItems)
	write("rosters/eml.json", emlRoster)
	if !l.reload(context.Background(), time.Now()) {
		t.Fatal("not loaded")
	}
	for id, want := range map[string]string{
		emlChampion: "eml_s1 eml_s1_finalist eml_s1_champion free",
		emlFinalist: "eml_s1 eml_s1_finalist free",
		emlPlayer:   "eml_s1 free",
		emlNobody:   "free",
		"":          "free",
	} {
		if got := ownedOf(t, id); got != want {
			t.Errorf("%q owns %q, want %q", id, got, want)
		}
	}
	// A client that claims the tag anyway: the slot goes back to the default; the champion keeps it.
	for id, want := range map[string]string{emlNobody: evr.DefaultCosmeticLoadout().Tag, emlPlayer: evr.DefaultCosmeticLoadout().Tag, emlChampion: "rwd_tag_eml_s1_champion"} {
		owned, err := profileOwnedCosmetics(catalogPlayer(id, "{}"))
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := EquipAndSanitize(evr.DefaultCosmeticLoadout(), "tag", "rwd_tag_eml_s1_champion", owned, nil)
		if err != nil || got.Tag != want {
			t.Errorf("%s equips the champion tag: %q (%v), want %q", id, got.Tag, err, want)
		}
	}
	if cosmeticDefaults(false)["arena"]["rwd_tag_eml_s1"] || allCosmetics["arena"]["rwd_tag_eml_s1"] {
		t.Error("one player's item reached the shared set")
	}
	// Given by hand (the wallet), as before.
	owned, _ := profileOwnedCosmetics(catalogPlayer(emlNobody, `{"cosmetic:arena:rwd_tag_byhand": 1}`))
	if !owned["arena"]["rwd_tag_byhand"] {
		t.Error("an item given by hand is not owned")
	}
}

func TestCosmeticCatalog_ChangesWithoutARestart(t *testing.T) {
	l, write := catalogForTest(t, "")
	ctx := context.Background()
	write("items.json", emlItems)
	l.reload(ctx, time.Now())
	if got := ownedOf(t, emlPlayer); got != "free" {
		t.Fatalf("without a roster: %q", got)
	}
	write("rosters/eml.json", emlRoster)
	if !l.reload(ctx, time.Now()) || ownedOf(t, emlPlayer) != "eml_s1 free" {
		t.Fatal("the roster was not taken up")
	}
	if l.reload(ctx, time.Now()) {
		t.Error("nothing changed, yet it says so (every player would get their profile again)")
	}
	// Broken files change nothing.
	for _, bad := range []string{`{`, `{"1": {"winner": ["` + emlNobody + `"]}}`, `{"1": {"player": ["bob"]}}`, `{"1": {"player": [100000000000000004]}}`} {
		write("rosters/eml.json", bad)
		if l.reload(ctx, time.Now()) || ownedOf(t, emlPlayer) != "eml_s1 free" || ownedOf(t, emlNobody) != "free" {
			t.Errorf("a broken roster was used: %s", bad)
		}
	}
	// Off the roster, off the tag; a new item is there at once.
	write("rosters/eml.json", `{"2": {"player": ["`+emlPlayer+`"]}}`)
	if !l.reload(ctx, time.Now()) || ownedOf(t, emlPlayer) != "eml_s2 free" {
		t.Errorf("after the change: %q", ownedOf(t, emlPlayer))
	}
	if err := os.Remove(filepath.Join(l.dir, "rosters", "eml.json")); err != nil {
		t.Fatal(err)
	}
	if !l.reload(ctx, time.Now()) || ownedOf(t, emlPlayer) != "free" {
		t.Error("the roster is gone, its items are not")
	}
}

func TestCosmeticCatalog_RefusesWhatItMustNotOpen(t *testing.T) {
	for name, item := range map[string]string{
		"the game's own":      `{"name": "rwd_tag_s1_vrml_s1_champion", "kind": "tag", "rarity": "superb", "unlock": {"everyone": true}}`,
		"a misspelled rule":   `{"name": "rwd_tag_x", "kind": "tag", "rarity": "superb", "unlocks": {"everyone": true}}`,
		"an empty rule":       `{"name": "rwd_tag_x", "kind": "tag", "rarity": "superb", "unlock": {}}`,
		"both rules":          `{"name": "rwd_tag_x", "kind": "tag", "rarity": "superb", "unlock": {"everyone": true, "league": "eml", "season": "1", "prestige": "player"}}`,
		"an unknown prestige": `{"name": "rwd_tag_x", "kind": "tag", "rarity": "superb", "unlock": {"league": "eml", "season": "1", "prestige": "best"}}`,
		"a path as a name":    `{"name": "../x", "kind": "tag", "rarity": "superb"}`,
	} {
		if _, err := parseCatalogItems([]byte(`{"items": [` + item + `]}`)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := newCosmeticCatalogLoader("x", "http://cdn.example/items.json", nil, nil); err == nil {
		t.Error("a published list over plain http was accepted")
	}
}

func TestCosmeticCatalog_PublishedList(t *testing.T) {
	body, asked, unchanged := emlItems, 0, 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.Header.Get("If-None-Match") == `"1"` && body == emlItems {
			unchanged++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"1"`)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	l, _ := catalogForTest(t, srv.URL)
	l.client = srv.Client()
	ctx, now := context.Background(), time.Now()
	if !l.reload(ctx, now) || ownedOf(t, emlNobody) != "free" {
		t.Fatal("the published list was not taken")
	}
	l.reload(ctx, now.Add(time.Minute))
	if asked != 1 {
		t.Errorf("asked %d times within a minute", asked)
	}
	l.reload(ctx, now.Add(6*time.Minute))
	if unchanged != 1 {
		t.Errorf("an unchanged list came again")
	}
	body = `{"items": [{"name": "rwd_tag_s1_vrml_s1", "kind": "tag", "rarity": "superb", "unlock": {"everyone": true}}]}`
	if l.reload(ctx, now.Add(12*time.Minute)) || ownedOf(t, emlNobody) != "free" {
		t.Error("a published list that opens a VRML tag was used")
	}
	// A start while the CDN is down has the last good one.
	srv.Close()
	again, _ := newCosmeticCatalogLoader(l.dir, srv.URL, l.logger, nil)
	activeCosmeticCatalog.Store(nil)
	if !again.reload(ctx, now) || ownedOf(t, emlNobody) != "free" {
		t.Error("no list without the CDN")
	}
}

func TestCosmeticCatalog_AssetSiteCannotGiveLeagueItems(t *testing.T) {
	l, write := catalogForTest(t, "")
	write("items.json", emlItems)
	l.reload(context.Background(), time.Now())
	c := &stockCatalog{byName: map[string]int{}}
	can := map[string]bool{}
	for _, it := range c.all() {
		can[it.Name] = it.Grantable
	}
	b, _ := json.Marshal(can)
	if len(can) != 6 || !can["rwd_tag_byhand"] || can["rwd_tag_eml_s1_champion"] || can["rwd_tag_free"] {
		t.Errorf("grantable: %s", b)
	}
	if it, ok := c.item("rwd_tag_eml_s1"); !ok || it.Grantable || it.Why != "EML results grant it" {
		t.Errorf("item: %+v %v", it, ok)
	}
}

func TestCosmeticCatalog_ExampleFilesHold(t *testing.T) {
	l, _ := catalogForTest(t, "")
	l.dir = filepath.Join("..", "docs", "cosmetics-example")
	if !l.reload(context.Background(), time.Now()) {
		t.Fatal("not loaded")
	}
	c := activeCosmeticCatalog.Load()
	if len(c.items) != 15 || ownedOf(t, emlNobody) != "" {
		t.Errorf("%d items, a stranger owns %q", len(c.items), ownedOf(t, emlNobody))
	}
	b, err := os.ReadFile(filepath.Join(l.dir, "leagues", "eml.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := parseLeagueConfig(b); err != nil || len(cfg.Seasons) != 6 {
		t.Errorf("league file: %v", err)
	}
}
