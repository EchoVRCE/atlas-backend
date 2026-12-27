package server

// The asset site's "All cosmetics" tab: the game's stock catalogue (every item the game ships), with icons, and who in
// a guild was given which stock item.
//
// The catalogue is exported once from a game install by the stockcat tool (EVR-Runtime HANDOFF): <dir>/catalog.json
// (name, display_name, description, kind, rarity, icon) and <dir>/icons/<16 hex>.png (128 px). Directory: runtime env
// EVR_ASSETS_STOCK_CATALOG, else "catalog" in atlas's working directory. Missing: the tab says so, nothing else changes.
//
// Granting a stock item writes the same wallet keys as a guild cosmetic (cosmetic:arena|combat:<name>). Ownership is
// per player, in every guild. Not grantable here: items every player already has (cosmeticDefaults), and VRML items
// (their VRML entitlements grant and revoke them).

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	assetStockEnv        = "EVR_ASSETS_STOCK_CATALOG"
	assetStockCollection = "EVRAssetSite"
)

var (
	stockIconPattern = regexp.MustCompile(`^[0-9a-f]{16}\.png$`)
	stockSkipKinds   = map[string]bool{"xp": true, "currency": true, "loadout": true} // not wallet cosmetics
)

type stockItem struct {
	Name        string       `json:"name"`
	DisplayName string       `json:"display_name"`
	Description string       `json:"description,omitempty"`
	Kind        string       `json:"kind"`
	Rarity      string       `json:"rarity"`
	Icon        string       `json:"icon,omitempty"`
	Default     bool         `json:"default"`             // every player has it
	Grantable   bool         `json:"grantable"`           // a manager can give it here
	Why         string       `json:"why,omitempty"`       // why not grantable
	Colors      [][3]float32 `json:"colors,omitempty"`    // tints and emissives
	GameName    string       `json:"game_name,omitempty"` // the game's own display name, when a stock fix renames it
	Stub        bool         `json:"stub,omitempty"`      // the game's icon is a STUB placeholder
}

type stockCatalog struct {
	dir        string
	items      []stockItem
	byName     map[string]int
	sums       map[string][32]byte // icon -> sha256 of its PNG
	fixedIcons map[string][]byte   // icon -> the drawn icon of a STUB tint or emissive (stock fixes)
}

// releaseStockItems: cosmetics EVR-Runtime releases ship as models (runtime src/cosmetics/cosmetics_items.h: their
// meshes ride in a release package set, never the CDN). The game's own catalogue predates them, so they are added here
// and given out like any stock item. A player sees one only with a runtime version that carries its set. Icons:
// <dir>/icons/<icon>.png like the rest (the exporter does not know them: drawn from NewCosmetics' icon textures).
var releaseStockItems = []stockItem{
	{Name: "rwd_chassis_le2_delta_a", DisplayName: "Delta-13", Description: "Delta Squad soldier, Lone Echo II", Kind: "chassis", Rarity: "story", Icon: "57c8bcce0355ae83"},
	{Name: "rwd_chassis_le1_jack_a", DisplayName: "Jack", Description: "Jack, Lone Echo", Kind: "chassis", Rarity: "story", Icon: "d61eb3df90c1f617"},
	{Name: "rwd_booster_le2_delta_a", DisplayName: "Delta-13", Description: "Delta Squad jetpack, Lone Echo II", Kind: "booster", Rarity: "story", Icon: "c4ef139859107c83"},
	{Name: "rwd_booster_le1_jack_a", DisplayName: "Jack", Description: "Jack's backpack, Lone Echo", Kind: "booster", Rarity: "story", Icon: "d68d9470c69bb3c5"},
}

// loadStockCatalog reads <dir>/catalog.json. `isDefault` says whether every player owns an item.
func loadStockCatalog(dir string, isDefault func(name string) bool) (*stockCatalog, error) {
	b, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return nil, err
	}
	var raw []stockItem
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	raw = append(raw, releaseStockItems...) // a catalogue that already lists one keeps its own (first wins)
	c := &stockCatalog{dir: dir, byName: map[string]int{}, sums: map[string][32]byte{}}
	for _, it := range raw {
		if it.Name == "" || stockSkipKinds[it.Kind] {
			continue
		}
		if _, dup := c.byName[it.Name]; dup {
			continue
		}
		if it.DisplayName == "" {
			it.DisplayName = it.Name
		}
		if clean := cleanStockName(it.DisplayName); clean != it.DisplayName {
			it.GameName, it.DisplayName = it.DisplayName, clean
		}
		if named, ok := stockNames[it.Name]; ok && named != it.DisplayName {
			if it.GameName == "" {
				it.GameName = it.DisplayName
			}
			it.DisplayName = named
		}
		it.Default = isDefault(it.Name)
		switch {
		case it.Default:
			it.Why = "every player has it"
		case strings.Contains(it.Name, "vrml"):
			it.Why = "VRML entitlements grant it"
		default:
			it.Grantable = true
		}
		c.byName[it.Name] = len(c.items)
		c.items = append(c.items, it)
	}
	c.markStubIcons()
	return c, nil
}

func (c *stockCatalog) item(name string) (stockItem, bool) {
	if c == nil {
		return stockItem{}, false
	}
	if i, ok := c.byName[name]; ok {
		return c.items[i], true
	}
	for _, it := range catalogStockItems() {
		if it.Name == name {
			return it, true
		}
	}
	return stockItem{}, false
}

// all: the game's items and the cosmetics catalogue's (evr_cosmetic_catalog.go), which may change while atlas runs.
func (c *stockCatalog) all() []stockItem {
	out := slices.Clone(c.items)
	for _, it := range catalogStockItems() {
		if _, own := c.byName[it.Name]; !own {
			out = append(out, it)
		}
	}
	return out
}

// stockIcon serves <dir>/icons/<16 hex>.png (public: they are the game's own icons).
func (s *AssetSite) stockIcon(w http.ResponseWriter, r *http.Request, file string) {
	if s.stock == nil || !stockIconPattern.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	b, ok := s.stock.stockIconBytes(file)
	if !ok && s.catalogDir != "" {
		if own, err := os.ReadFile(filepath.Join(s.catalogDir, "icons", file)); err == nil {
			b, ok = own, true
		}
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(b)
}

// stockList: GET api/guilds/<gid>/stock -> the catalogue and this guild's stock grants.
func (s *AssetSite) stockList(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	if s.stock == nil {
		cdnJSON(w, http.StatusOK, map[string]any{"available": false, "items": []stockItem{}, "grants": map[string][]CDNGrant{}})
		return
	}
	grants, err := s.dir.StockGrants(r.Context(), sc.guild.GroupID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	cdnJSON(w, http.StatusOK, map[string]any{"available": true, "items": s.stock.all(), "grants": grants})
}

// stockGrant: POST api/guilds/<gid>/stock/<name>/grants {user_id, discord_id, name, owned}.
func (s *AssetSite) stockGrant(w http.ResponseWriter, r *http.Request, sc siteCtx, name string) {
	it, ok := s.stock.item(name)
	if !ok {
		cdnError(w, http.StatusNotFound, "no such stock cosmetic")
		return
	}
	if !it.Grantable {
		cdnError(w, http.StatusForbidden, "this item can't be given here: "+it.Why)
		return
	}
	var req struct {
		UserID    string `json:"user_id"`
		DiscordID string `json:"discord_id"`
		Name      string `json:"name"`
		Owned     bool   `json:"owned"`
	}
	if err := readSiteJSON(r, &req); err != nil || uuid.FromStringOrNil(req.UserID).IsNil() {
		cdnError(w, http.StatusBadRequest, "user_id must be an atlas user id")
		return
	}
	ctx := r.Context()
	if !s.dir.IsMember(ctx, sc.guild.GroupID, req.UserID) {
		cdnError(w, http.StatusBadRequest, "that player is not a member of this guild")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	grants, err := s.dir.StockGrants(ctx, sc.guild.GroupID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	if err := s.dir.SetOwned(ctx, req.UserID, it.Name, req.Owned); err != nil {
		cdnError(w, http.StatusInternalServerError, "could not update the player's items")
		return
	}
	list := slices.DeleteFunc(grants[it.Name], func(g CDNGrant) bool { return g.UserID == req.UserID })
	if req.Owned {
		list = append(list, CDNGrant{UserID: req.UserID, DiscordID: req.DiscordID, Name: req.Name, At: s.now().UTC()})
	}
	if len(list) == 0 {
		delete(grants, it.Name)
	} else {
		grants[it.Name] = list
	}
	if err := s.dir.PutStockGrants(ctx, sc.guild.GroupID, grants); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "guild": sc.guild.GroupID, "item": it.Name, "target": req.UserID, "owned": req.Owned}).Info("asset site: stock cosmetic grant changed")
	if list == nil {
		list = []CDNGrant{}
	}
	cdnJSON(w, http.StatusOK, map[string]any{"item": it.Name, "grants": list})
}

// ---- storage (nk) ----

func stockGrantsKey(groupID string) string { return "stock_grants_" + groupID }

func (d nkAssetDirectory) StockGrants(ctx context.Context, groupID string) (map[string][]CDNGrant, error) {
	objs, err := d.nk.StorageRead(ctx, []*runtime.StorageRead{{Collection: assetStockCollection, Key: stockGrantsKey(groupID), UserID: SystemUserID}})
	if err != nil {
		return nil, err
	}
	out := map[string][]CDNGrant{}
	if len(objs) > 0 && objs[0].GetValue() != "" {
		if err := json.Unmarshal([]byte(objs[0].GetValue()), &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (d nkAssetDirectory) PutStockGrants(ctx context.Context, groupID string, grants map[string][]CDNGrant) error {
	b, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	_, err = d.nk.StorageWrite(ctx, []*runtime.StorageWrite{{Collection: assetStockCollection, Key: stockGrantsKey(groupID), UserID: SystemUserID,
		Value: string(b), PermissionRead: runtime.STORAGE_PERMISSION_NO_READ, PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE}})
	return err
}

// isDefaultCosmetic: every player owns it (any mode).
func isDefaultCosmetic(name string) bool {
	for _, items := range cosmeticDefaults(false) {
		if items[name] {
			return true
		}
	}
	return false
}
