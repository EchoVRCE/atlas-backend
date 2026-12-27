package server

// Poster packs: every lobby poster comes from the AtlasCDN. Two zips hold the poster textures for every lobby, the
// default one and any season lobby: PCVR-Posters.zip (PC) and Quest-Posters.zip (Quest). Each entry of a zip is one
// texture file under its stock resource key, "<type hex>/<name hex>" (PC descriptor 4a4c32c49300b8a0 + payload
// beac1969cb7b8861, Quest descriptor e2efe7289d5985b8 + payload 489bb35d53ca50e9), names such as
// lobby_poster_array_4k_emi. At boot Atlas stores them as one global stock_fix asset per platform, so every guild's
// index carries them and EVR-Runtime serves them in place of the stock textures (a stock name needs no names set).
//
// The main lobby poster is evr_lobby_poster, which a guild sets on the asset site. Its default is the pack's main
// poster (ui_mpl_poster_echo_pass) under that name, stored in the fallback tier: it ranks after a guild's own and its
// allowed guilds' assets, so a guild's poster still replaces it. A Global Operator changes the default for everyone by
// uploading a poster with guild_id "fallback" (a lower asset id than posterDefaultID wins).
//
// EVR_ASSETS_POSTERS_PC / EVR_ASSETS_POSTERS_QUEST name the zips (default posters/PCVR-Posters.zip and
// posters/Quest-Posters.zip, relative to Atlas's working folder). EVR_ASSETS_POSTERS=0 removes the packs.

import (
	"archive/zip"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
)

const (
	posterPackEnv        = "EVR_ASSETS_POSTERS"
	posterPackPCEnv      = "EVR_ASSETS_POSTERS_PC"
	posterPackQuestEnv   = "EVR_ASSETS_POSTERS_QUEST"
	posterPackPCDefault  = "posters/PCVR-Posters.zip"
	posterPackQstDefault = "posters/Quest-Posters.zip"
	posterPackIDPrefix   = stockFixIDPrefix + "posters-"
	// posterDefaultID sorts after any asset id an operator is likely to pick, so an uploaded fallback poster wins.
	posterDefaultID = "zz-default-lobby-poster"
	// posterMainName: ui_mpl_poster_echo_pass, the pack's main poster.
	posterMainName = "3fa6d25bc24a7b01"
)

var posterPackEntry = regexp.MustCompile(`^([0-9a-f]{16})/([0-9a-f]{16})$`)

// posterPack: one platform's zip.
type posterPack struct {
	Platform string // pc | quest
	Path     string
}

func posterPacks(vars map[string]string) []posterPack {
	if vars[posterPackEnv] == "0" {
		return nil
	}
	pc, quest := vars[posterPackPCEnv], vars[posterPackQuestEnv]
	if pc == "" {
		pc = posterPackPCDefault
	}
	if quest == "" {
		quest = posterPackQstDefault
	}
	return []posterPack{{"pc", pc}, {"quest", quest}}
}

// posterTypes: the texture file types a platform's pack may hold, (descriptor, payload).
func posterTypes(platform string) (string, string) {
	if platform == "quest" {
		return texTypeQuestDescriptor, texTypeQuestPayload
	}
	return texTypePCDescriptor, texTypePCPayload
}

// readPosterPack: the zip's texture files, keyed "<type>/<name>", each checked to be a texture file of the platform.
func readPosterPack(p posterPack) (map[string][]byte, error) {
	z, err := zip.OpenReader(p.Path)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	desc, payload := posterTypes(p.Platform)
	out := map[string][]byte{}
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := path.Clean(f.Name)
		m := posterPackEntry.FindStringSubmatch(name)
		if m == nil {
			return nil, fmt.Errorf("%s: entry %q is not <type hex>/<name hex>", p.Path, f.Name)
		}
		if m[1] != desc && m[1] != payload {
			return nil, fmt.Errorf("%s: entry %q is not a %s texture file", p.Path, f.Name, p.Platform)
		}
		if f.UncompressedSize64 == 0 || f.UncompressedSize64 > atlasCDNMaxFileSize {
			return nil, fmt.Errorf("%s: entry %q size %d", p.Path, f.Name, f.UncompressedSize64)
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(io.LimitReader(r, atlasCDNMaxFileSize+1))
		r.Close()
		if err != nil {
			return nil, err
		}
		if uint64(len(b)) != f.UncompressedSize64 {
			return nil, fmt.Errorf("%s: entry %q read %d of %d bytes", p.Path, f.Name, len(b), f.UncompressedSize64)
		}
		out[name] = b
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no texture files", p.Path)
	}
	return out, nil
}

// posterPackAssets: the global pack assets and the default main poster for the packs that can be read. A pack that
// is missing or bad is reported and left out (its platform shows the stock posters), never half stored.
func (s *AssetSite) posterPackAssets(packs []posterPack) (out []CDNAsset, problems []string) {
	def := CDNAsset{AssetID: posterDefaultID, GuildID: atlasCDNFallback, Kind: "poster", Title: "Default lobby poster",
		Description: "The main lobby poster for a guild that has not set its own (from the poster packs).", CreatedBy: SystemUserID}
	for _, p := range packs {
		files, err := readPosterPack(p)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		keys := make([]string, 0, len(files))
		for k := range files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		a := CDNAsset{AssetID: posterPackIDPrefix + p.Platform, GuildID: atlasCDNGlobal, Kind: stockFixKind,
			Title: "Lobby posters (" + p.Platform + ")", Description: "Every lobby's poster textures: " + p.Path, CreatedBy: SystemUserID}
		stored := map[string]CDNFile{}
		for _, k := range keys {
			m := posterPackEntry.FindStringSubmatch(k)
			sha, err := s.cdn.storeBytes(files[k])
			if err != nil {
				problems = append(problems, err.Error())
				a.Files = nil
				break
			}
			f := CDNFile{Platform: p.Platform, Type: m[1], Name: m[2], SHA256: sha, Size: int64(len(files[k]))}
			stored[k] = f
			a.Files = append(a.Files, f)
		}
		if a.Files == nil {
			continue
		}
		out = append(out, a)
		desc, payload := posterTypes(p.Platform)
		d, okD := stored[desc+"/"+posterMainName]
		pl, okP := stored[payload+"/"+posterMainName]
		if okD && okP {
			d.Name, pl.Name = symHex(assetLobbyPoster), symHex(assetLobbyPoster)
			def.Files = append(def.Files, d, pl)
		}
	}
	if len(def.Files) > 0 {
		out = append(out, def)
	}
	return out, problems
}

// posterPackManaged: the assets applyStockFixes keeps in step with the packs.
func posterPackManaged(a CDNAsset) bool {
	return a.AssetID == posterDefaultID && a.GuildID == atlasCDNFallback
}

func (s *AssetSite) loadPosterPacks() []CDNAsset {
	if s.cdn == nil || len(s.posterPacks) == 0 {
		return nil
	}
	want, problems := s.posterPackAssets(s.posterPacks)
	for _, p := range problems {
		s.logger.WithField("problem", p).Warn("asset site: poster pack not used")
	}
	s.logger.WithField("assets", len(want)).Info("asset site: poster packs")
	return want
}
