package server

// Stock fixes: the game ships some items with work-in-progress names ("S7? Lancer", "Store 5? Borealis", "?? Dawn")
// and STUB placeholder icons. Atlas fixes them for every player with one global AtlasCDN asset per item (kind
// stock_fix, so every guild's index carries it):
//
//   - a spec {"internal_name", "display_name"} (type evr_cdn_stock_fix) that EVR-Runtime applies to the stock item
//     list in place (cdn_catalog.h ApplyStockFixes);
//   - for a tint or emissive whose icon is a STUB, the icon drawn the way the game draws them (colourItemIcon, from
//     the item's own colours), served under the stock icon's own texture name. PC only: EVR-Runtime is PC.
//
// A STUB icon is one whose picture several different texture names share (the catalogue's icons/<name>.png have the
// same bytes). The fixes follow the catalogue: they are made again at every boot, and a fix the catalogue no longer
// needs is removed. EVR_ASSETS_STOCK_FIXES=0 turns them off (and removes them).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	stockFixKind     = "stock_fix"
	stockFixEnv      = "EVR_ASSETS_STOCK_FIXES"
	stockFixIDPrefix = "stockfix-"
)

var (
	atlasCDNStockFixType = symHex("evr_cdn_stock_fix")
	stockNamePrefix      = regexp.MustCompile(`^(?:S\d+\s*\?|Store\s*\d+\s*\?|\?\?)\s*`)
)

// stockNames: display names chosen for stock items the game left unnamed (or misnamed). They win over the game's.
var stockNames = map[string]string{
	"rwd_tint_0026": "Royal Jade",
	"rwd_tint_0027": "Mirage",
}

// cleanStockName drops a work-in-progress prefix from a stock display name.
func cleanStockName(s string) string {
	if c := strings.TrimSpace(stockNamePrefix.ReplaceAllString(s, "")); c != "" {
		return c
	}
	return s
}

// markStubIcons flags the items whose icon picture other texture names share, and draws a tint's or an emissive's.
func (c *stockCatalog) markStubIcons() {
	byPicture := map[[32]byte][]string{}
	for _, it := range c.items {
		if it.Icon == "" || slices.Contains(byPicture[c.iconSum(it.Icon)], it.Icon) {
			continue
		}
		sum := c.iconSum(it.Icon)
		byPicture[sum] = append(byPicture[sum], it.Icon)
	}
	c.fixedIcons = map[string][]byte{}
	for i := range c.items {
		it := &c.items[i]
		if it.Icon == "" || len(byPicture[c.iconSum(it.Icon)]) < 2 {
			continue
		}
		it.Stub = true
		if (it.Kind == "tint" && len(it.Colors) == 2) || (it.Kind == "emissive" && len(it.Colors) >= 1) {
			c.fixedIcons[it.Icon] = colourItemIcon(it.Kind, it.Colors)
		}
	}
}

func (c *stockCatalog) iconSum(icon string) [32]byte {
	if s, ok := c.sums[icon]; ok {
		return s
	}
	b, err := os.ReadFile(filepath.Join(c.dir, "icons", icon+".png"))
	s := sha256.Sum256(b)
	if err != nil {
		s = sha256.Sum256([]byte("missing:" + icon)) // unreadable icons never match each other
	}
	c.sums[icon] = s
	return s
}

// stockFixAssets: the global assets the catalogue needs, each item's spec and (STUB icon) PC texture stored.
func (s *AssetSite) stockFixAssets() ([]CDNAsset, error) {
	var out []CDNAsset
	for _, it := range s.stock.items {
		icon := s.stock.fixedIcons[it.Icon]
		if it.GameName == "" && icon == nil {
			continue
		}
		spec, err := json.Marshal(map[string]string{"internal_name": it.Name, "display_name": it.DisplayName})
		if err != nil {
			return nil, err
		}
		specSHA, err := s.cdn.storeBytes(spec)
		if err != nil {
			return nil, err
		}
		a := CDNAsset{AssetID: stockFixIDPrefix + it.Name, GuildID: atlasCDNGlobal, Kind: stockFixKind,
			Title: it.DisplayName, Description: "Stock item fix: " + it.Name, CreatedBy: SystemUserID,
			Files: []CDNFile{{Platform: "pc", Type: atlasCDNStockFixType, Name: symHex(it.Name), SHA256: specSHA, Size: int64(len(spec))}}}
		if icon != nil {
			img, err := decodePNG(icon)
			if err != nil {
				return nil, err
			}
			pc := EncodePCTexture(img, true)
			for _, part := range []struct {
				typ string
				b   []byte
			}{{texTypePCDescriptor, pc.Descriptor}, {texTypePCPayload, pc.Payload}} {
				sha, err := s.cdn.storeBytes(part.b)
				if err != nil {
					return nil, err
				}
				a.Files = append(a.Files, CDNFile{Platform: "pc", Type: part.typ, Name: it.Icon, SHA256: sha, Size: int64(len(part.b))})
			}
			if a.PreviewSHA256, err = s.cdn.storeBytes(icon); err != nil {
				return nil, err
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// syncStockFixes makes the stored stock fixes match `want` (nil: none) and bumps the serial when anything changed.
func (s *AssetSite) syncStockFixes(ctx context.Context, want []CDNAsset) (added, removed int, err error) {
	assets, err := s.cdn.store.Assets(ctx)
	if err != nil {
		return 0, 0, err
	}
	have := map[string]CDNAsset{}
	for _, a := range assets {
		if (a.Kind == stockFixKind && a.GuildID == atlasCDNGlobal) || posterPackManaged(a) {
			have[a.AssetID] = a
		}
	}
	for _, a := range want {
		old, ok := have[a.AssetID]
		delete(have, a.AssetID)
		if ok && slices.Equal(old.Files, a.Files) && old.Title == a.Title {
			continue
		}
		a.UpdatedAt = s.now().UTC()
		if err := s.cdn.store.PutAsset(ctx, a); err != nil {
			return added, removed, err
		}
		added++
	}
	for id := range have {
		if err := s.cdn.store.DeleteAsset(ctx, id); err != nil {
			return added, removed, err
		}
		removed++
	}
	if added+removed > 0 {
		s.cdn.bump(ctx)
	}
	return added, removed, nil
}

// applyStockFixes runs at boot: the catalogue's fixes (or none when turned off) into the AtlasCDN.
func (s *AssetSite) applyStockFixes(ctx context.Context, enabled bool) {
	if s.cdn == nil {
		return
	}
	var want []CDNAsset
	if enabled && s.stock != nil {
		var err error
		if want, err = s.stockFixAssets(); err != nil {
			s.logger.WithField("error", err).Warn("asset site: stock fixes not made")
			return
		}
	}
	want = append(want, s.loadPosterPacks()...)
	added, removed, err := s.syncStockFixes(ctx, want)
	if err != nil {
		s.logger.WithField("error", err).Warn("asset site: stock fixes not saved")
		return
	}
	s.logger.WithFields(map[string]any{"fixes": len(want), "updated": added, "removed": removed}).Info("asset site: stock fixes")
}

// stockIconBytes: a catalogue icon as the site shows it (a STUB tint or emissive: its drawn icon).
func (c *stockCatalog) stockIconBytes(file string) ([]byte, bool) {
	if b, ok := c.fixedIcons[strings.TrimSuffix(file, ".png")]; ok {
		return bytes.Clone(b), true
	}
	b, err := os.ReadFile(filepath.Join(c.dir, "icons", file))
	return b, err == nil
}
