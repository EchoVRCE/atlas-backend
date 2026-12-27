package server

import (
	"archive/zip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writePosterZip writes a poster pack: name -> bytes, names "<type>/<name>".
func writePosterZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for name, body := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestPosterPacksServeEveryLobbyPosterAndAGuildPosterBeatsTheDefault(t *testing.T) {
	h := newSiteHarness(t)
	ctx := context.Background()
	dir := t.TempDir()
	const array = "a240a2bc051b2f23" // lobby_poster_array_4k_emi
	writePosterZip(t, filepath.Join(dir, "pc.zip"), map[string]string{
		texTypePCDescriptor + "/" + array:          "pc-desc-array",
		texTypePCPayload + "/" + array:             "pc-dds-array",
		texTypePCDescriptor + "/" + posterMainName: "pc-desc-main",
		texTypePCPayload + "/" + posterMainName:    "pc-dds-main",
	})
	writePosterZip(t, filepath.Join(dir, "quest.zip"), map[string]string{
		texTypeQuestPayload + "/" + array:             "q-astc-array",
		texTypeQuestDescriptor + "/" + posterMainName: "q-desc-main",
		texTypeQuestPayload + "/" + posterMainName:    "q-astc-main",
	})
	h.site.posterPacks = posterPacks(map[string]string{
		posterPackPCEnv: filepath.Join(dir, "pc.zip"), posterPackQuestEnv: filepath.Join(dir, "quest.zip")})
	h.site.applyStockFixes(ctx, true)

	index := func() map[string]cdnIndexEntry {
		env, err := h.cdn.signedIndex(ctx, siteGuildA)
		if err != nil {
			t.Fatal(err)
		}
		var idx cdnIndex
		json.Unmarshal([]byte(env.Index), &idx)
		got := map[string]cdnIndexEntry{}
		for _, e := range idx.Entries {
			got[e.Platform+"/"+e.Type+"/"+e.Name] = e
		}
		return got
	}
	got := index()
	if len(got) != 11 { // 4 + 3 pack files, + the default main poster on both platforms (2 + 2)
		t.Fatalf("entries %+v", got)
	}
	e := got["pc/"+texTypePCPayload+"/"+array]
	if e.Kind != stockFixKind || string(h.file(e.SHA256)) != "pc-dds-array" {
		t.Fatalf("pc array %+v", e)
	}
	if e := got["quest/"+texTypeQuestPayload+"/"+array]; string(h.file(e.SHA256)) != "q-astc-array" {
		t.Fatalf("quest array %+v", e)
	}
	main := got["pc/"+texTypePCPayload+"/"+symHex(assetLobbyPoster)]
	if main.Asset != posterDefaultID || string(h.file(main.SHA256)) != "pc-dds-main" {
		t.Fatalf("default main poster %+v", main)
	}
	if e := got["quest/"+texTypeQuestDescriptor+"/"+symHex(assetLobbyPoster)]; string(h.file(e.SHA256)) != "q-desc-main" {
		t.Fatalf("quest default main poster %+v", e)
	}

	// a guild's own main poster replaces the default; the pack stays
	sha, _ := h.cdn.storeBytes([]byte("guild-dds"))
	h.store.PutAsset(ctx, CDNAsset{AssetID: "poster-guild", GuildID: siteGuildA, Kind: "poster", Title: "g",
		Files: []CDNFile{{Platform: "pc", Type: texTypePCPayload, Name: symHex(assetLobbyPoster), SHA256: sha, Size: 9}}})
	got = index()
	if e := got["pc/"+texTypePCPayload+"/"+symHex(assetLobbyPoster)]; e.Asset != "poster-guild" {
		t.Fatalf("guild poster lost to the default: %+v", e)
	}
	if _, ok := got["pc/"+texTypePCPayload+"/"+array]; !ok {
		t.Fatal("pack gone")
	}

	// a second boot changes nothing; turned off, the packs and the default go
	serial, _ := h.store.Serial(ctx)
	h.site.applyStockFixes(ctx, true)
	if s, _ := h.store.Serial(ctx); s != serial {
		t.Fatalf("unchanged packs bumped the serial %d -> %d", serial, s)
	}
	h.site.posterPacks = posterPacks(map[string]string{posterPackEnv: "0"})
	h.site.applyStockFixes(ctx, true)
	got = index()
	if len(got) != 1 {
		t.Fatalf("turned off, still %+v", got)
	}
}

func TestPosterPackRefusesForeignEntries(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pc.zip")
	writePosterZip(t, p, map[string]string{texTypeQuestPayload + "/a240a2bc051b2f23": "x"})
	if _, err := readPosterPack(posterPack{"pc", p}); err == nil {
		t.Fatal("a Quest file in the PC pack was taken")
	}
	writePosterZip(t, p, map[string]string{"readme.txt": "x"})
	if _, err := readPosterPack(posterPack{"pc", p}); err == nil {
		t.Fatal("a stray file was taken")
	}
}
