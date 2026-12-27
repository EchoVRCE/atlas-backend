package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

const (
	siteGuildA  = "aaaaaaaa-1111-4111-8111-111111111111"
	siteGuildB  = "bbbbbbbb-2222-4222-8222-222222222222"
	siteManager = "10000000-0000-4000-8000-000000000001" // Asset Manager of guild A
	siteOtherM  = "20000000-0000-4000-8000-000000000002" // Asset Manager of guild B
	sitePlayer  = "30000000-0000-4000-8000-000000000003" // plain member of guild A
)

// fakeAssetDirectory: discord id "1" = siteManager (A), "2" = siteOtherM (B), "3" = sitePlayer (no role).
type fakeAssetDirectory struct {
	mu    sync.Mutex
	owned map[string]map[string]bool // user -> item -> owned
	stock map[string]map[string][]CDNGrant
	// RefreshAllProfiles calls (an item's "everyone" changed)
	refreshedAll int
}

func newFakeAssetDirectory() *fakeAssetDirectory {
	return &fakeAssetDirectory{owned: map[string]map[string]bool{}, stock: map[string]map[string][]CDNGrant{}}
}

func (d *fakeAssetDirectory) StockGrants(_ context.Context, groupID string) (map[string][]CDNGrant, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string][]CDNGrant{}
	for k, v := range d.stock[groupID] {
		out[k] = append([]CDNGrant(nil), v...)
	}
	return out, nil
}

func (d *fakeAssetDirectory) PutStockGrants(_ context.Context, groupID string, g map[string][]CDNGrant) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stock[groupID] = g
	return nil
}

func (d *fakeAssetDirectory) UserByDiscordID(_ context.Context, id string) (string, error) {
	switch id {
	case "1":
		return siteManager, nil
	case "2":
		return siteOtherM, nil
	case "3":
		return sitePlayer, nil
	}
	return "", ErrAccountNotFound
}

func (d *fakeAssetDirectory) ManagedGuilds(_ context.Context, userID, _ string) ([]siteGuild, error) {
	switch userID {
	case siteManager:
		return []siteGuild{{GroupID: siteGuildA, GuildID: "900", Name: "Echo Lounge", Why: "asset_manager"}}, nil
	case siteOtherM:
		return []siteGuild{{GroupID: siteGuildB, GuildID: "901", Name: "Echo Masters", Why: "asset_manager"}}, nil
	}
	return []siteGuild{}, nil
}

func (d *fakeAssetDirectory) GuildName(_ context.Context, groupID string) string {
	return map[string]string{siteGuildA: "Echo Lounge", siteGuildB: "Echo Masters"}[groupID]
}

func (d *fakeAssetDirectory) SearchMembers(_ context.Context, groupID, q string) ([]siteMember, error) {
	if groupID == siteGuildA && strings.Contains("player", q) {
		return []siteMember{{UserID: sitePlayer, DiscordID: "3", Name: "player"}}, nil
	}
	return []siteMember{}, nil
}

func (d *fakeAssetDirectory) IsMember(_ context.Context, groupID, userID string) bool {
	return (groupID == siteGuildA && (userID == sitePlayer || userID == siteManager)) || (groupID == siteGuildB && userID == siteOtherM)
}

func (d *fakeAssetDirectory) RefreshAllProfiles() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshedAll++
}

func (d *fakeAssetDirectory) SetOwned(_ context.Context, userID, item string, owned bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owned[userID] == nil {
		d.owned[userID] = map[string]bool{}
	}
	d.owned[userID][item] = owned
	return nil
}

type fakeOAuth struct{}

func (fakeOAuth) AuthURL(state string) string {
	return "https://discord.example/authorize?state=" + state
}
func (fakeOAuth) User(_ context.Context, code string) (siteMember, error) {
	return siteMember{DiscordID: code, Name: "user " + code}, nil
}
func (fakeOAuth) Configured() bool { return true }

type siteHarness struct {
	t     *testing.T
	srv   *httptest.Server
	cdn   *AtlasCDN
	dir   *fakeAssetDirectory
	store *memCDNStore
	site  *AssetSite
}

func newSiteHarness(t *testing.T) *siteHarness {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(nil)
	store := newMemCDNStore()
	auth := fakeCDNAuth{admins: map[string][]string{}, active: map[string]string{sitePlayer: siteGuildA, siteOtherM: siteGuildB}}
	logger := NewRuntimeGoLogger(loggerForTest(t))
	cdn := NewAtlasCDN(t.TempDir(), key, store, auth, logger)
	dir := newFakeAssetDirectory()
	site := NewAssetSite(cdn, dir, fakeOAuth{}, []byte("test-session-key"), true, "", logger)
	mux := http.NewServeMux()
	mux.Handle(atlasCDNPrefix, cdn)
	mux.Handle(assetSitePrefix, site)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &siteHarness{t: t, srv: srv, cdn: cdn, dir: dir, store: store, site: site}
}

// client signs in through the OAuth callback (the fake exchanges code = discord id).
func (h *siteHarness) client(discordID string) *http.Client {
	h.t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(h.srv.URL + assetSitePrefix + "auth/login")
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	resp, err = c.Get(h.srv.URL + assetSitePrefix + "auth/callback?code=" + discordID + "&state=" + loc.Query().Get("state"))
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Location"); got != assetSitePrefix {
		h.t.Fatalf("sign-in for %s redirected to %q", discordID, got)
	}
	return c
}

func (h *siteHarness) call(c *http.Client, method, path string, body any, want int) map[string]any {
	h.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		js, _ := json.Marshal(b)
		rd = bytes.NewReader(js)
	}
	req, _ := http.NewRequest(method, h.srv.URL+assetSitePrefix+"api/"+path, rd)
	req.Header.Set(assetSiteCSRFHeader, "1")
	resp, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != want {
		h.t.Fatalf("%s %s: status %d, want %d (%v)", method, path, resp.StatusCode, want, out)
	}
	return out
}

// uploadPNG sends b in chunks like the website does and returns its sha256.
func (h *siteHarness) uploadPNG(c *http.Client, guild string, b []byte) string {
	h.t.Helper()
	sum := sha256.Sum256(b)
	sha := hex.EncodeToString(sum[:])
	for off := 0; off < len(b); off += atlasCDNChunkMax {
		end := min(off+atlasCDNChunkMax, len(b))
		h.call(c, http.MethodPost, fmt.Sprintf("guilds/%s/upload?sha256=%s&size=%d&offset=%d", guild, sha, len(b), off), b[off:end], http.StatusOK)
	}
	return sha
}

func testPNG(w, h int, c color.NRGBA) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := c
			v.R = uint8((x * 255) / max(w-1, 1)) // a gradient, so a resize is visible
			img.SetNRGBA(x, y, v)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// noisyPNG compresses badly, so it needs several chunks.
func noisyPNG(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	seed := uint32(7)
	for i := range img.Pix {
		seed = seed*1664525 + 1013904223
		img.Pix[i] = uint8(seed >> 24)
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// guildIndex is the index a player of the guild's gets from /evr/cdn/index, signature checked.
func (h *siteHarness) guildIndex(player string) cdnIndex {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+atlasCDNPrefix+"index", nil)
	req.Header.Set("Authorization", "Bearer "+player)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var env cdnEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil || resp.StatusCode != http.StatusOK {
		h.t.Fatalf("index for %s: %d %v", player, resp.StatusCode, err)
	}
	if !verifyCDNEnvelope(env, h.cdn.key.Public().(ed25519.PublicKey)) {
		h.t.Fatal("index signature does not verify")
	}
	var idx cdnIndex
	if err := json.Unmarshal([]byte(env.Index), &idx); err != nil {
		h.t.Fatal(err)
	}
	return idx
}

func (h *siteHarness) file(sha string) []byte {
	h.t.Helper()
	resp, err := http.Get(h.srv.URL + atlasCDNPrefix + "files/" + sha)
	if err != nil || resp.StatusCode != http.StatusOK {
		h.t.Fatalf("file %s: %v %v", sha, err, resp)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return buf.Bytes()
}

func TestAssetSite_SignInListsManagedGuilds(t *testing.T) {
	h := newSiteHarness(t)
	me := h.call(h.client("1"), http.MethodGet, "me", nil, http.StatusOK)
	guilds := me["guilds"].([]any)
	if len(guilds) != 1 || guilds[0].(map[string]any)["group_id"] != siteGuildA {
		t.Fatalf("guilds = %v", guilds)
	}
	// A member without the role manages nothing, and cannot reach another guild's API.
	p := h.client("3")
	if g := h.call(p, http.MethodGet, "me", nil, http.StatusOK)["guilds"].([]any); len(g) != 0 {
		t.Fatalf("player guilds = %v", g)
	}
	h.call(p, http.MethodGet, "guilds/"+siteGuildA+"/assets", nil, http.StatusForbidden)
	// Unknown Discord account: no session.
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, _ := c.Get(h.srv.URL + assetSitePrefix + "api/me")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous me: %d", resp.StatusCode)
	}
}

func TestAssetSite_RejectsMissingCSRFHeaderAndForgedCookie(t *testing.T) {
	h := newSiteHarness(t)
	c := h.client("1")
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+assetSitePrefix+"api/guilds/"+siteGuildA+"/poster", strings.NewReader("{}"))
	resp, _ := c.Do(req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without %s: %d", assetSiteCSRFHeader, resp.StatusCode)
	}
	forged, _ := json.Marshal(siteUser{UserID: siteManager, DiscordID: "1", Expires: time.Now().Add(time.Hour).Unix()})
	req, _ = http.NewRequest(http.MethodGet, h.srv.URL+assetSitePrefix+"api/me", nil)
	req.AddCookie(&http.Cookie{Name: assetSiteCookie, Value: (&AssetSite{key: []byte("wrong")}).sign(forged)})
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged cookie: %d", resp.StatusCode)
	}
}

func TestAssetSite_DecalUploadConvertsAndSignsIntoTheIndex(t *testing.T) {
	h := newSiteHarness(t)
	c := h.client("1")
	art := noisyPNG(300, 220) // > one chunk
	if len(art) <= atlasCDNChunkMax {
		t.Fatalf("test PNG is %d bytes: want more than one chunk", len(art))
	}
	artSHA := h.uploadPNG(c, siteGuildA, art)
	thumbSHA := h.uploadPNG(c, siteGuildA, testPNG(200, 200, color.NRGBA{0, 120, 255, 255}))
	a := h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", map[string]any{
		"kind": "decal", "name": "Midnight Fox", "description": "A fox", "rarity": "legendary",
		"image_sha256": artSHA, "thumbnail_sha256": thumbSHA,
	}, http.StatusOK)
	item := a["item"].(map[string]any)
	internal := item["internal_name"].(string)
	if internal != "rwd_decal_gaaaaaaaa_midnight_fox" {
		t.Fatalf("internal name %q", internal)
	}
	if conv := a["conversion"].(map[string]any); conv["pc"] != "b8g8r8a8_srgb 300x220" || conv["quest"] != "astc-solid 300x220" {
		t.Fatalf("conversion %v", conv)
	}

	idx := h.guildIndex(sitePlayer)
	byPart := map[string]cdnIndexEntry{}
	for _, e := range idx.Entries {
		byPart[e.Platform+"/"+e.Type+"/"+e.Name] = e
	}
	tex, icon := symHex(internal), symHex(internal+"_icon")
	for _, want := range []string{
		"pc/" + texTypePCDescriptor + "/" + tex, "pc/" + texTypePCPayload + "/" + tex,
		"quest/" + texTypeQuestDescriptor + "/" + tex, "quest/" + texTypeQuestPayload + "/" + tex,
		"pc/" + texTypePCDescriptor + "/" + icon, "pc/" + texTypePCPayload + "/" + icon,
		"/" + atlasCDNItemType + "/" + symHex(internal),
	} {
		if _, ok := byPart[want]; !ok {
			t.Fatalf("index lacks %s; entries: %v", want, idx.Entries)
		}
	}

	// The PC texture: 256-byte descriptor naming the payload, DDS of 300x220 B8G8R8A8.
	desc := h.file(byPart["pc/"+texTypePCDescriptor+"/"+tex].SHA256)
	dds := h.file(byPart["pc/"+texTypePCPayload+"/"+tex].SHA256)
	le := binary.LittleEndian
	if len(desc) != 256 || le.Uint32(desc[192+4:]) != 300 || le.Uint32(desc[192+8:]) != 220 || le.Uint32(desc[192+24:]) != 91 ||
		le.Uint32(desc[244:]) != uint32(len(dds)) || le.Uint32(desc[248:]) != 300*4 {
		t.Fatalf("PC descriptor %x", desc[192:])
	}
	if string(dds[:4]) != "DDS " || string(dds[84:88]) != "DX10" || le.Uint32(dds[128:]) != 91 || len(dds) != 148+300*220*4 {
		t.Fatalf("DDS header / size wrong (%d bytes)", len(dds))
	}
	// Pixel (0,0) of the art in BGRA order.
	src, _ := png.Decode(bytes.NewReader(art))
	px := color.NRGBAModel.Convert(src.At(0, 0)).(color.NRGBA) // straight alpha, as DDS B8G8R8A8 stores it
	if dds[148] != px.B || dds[149] != px.G || dds[150] != px.R || dds[151] != px.A {
		t.Fatalf("first pixel %x, want BGRA of %v", dds[148:152], src.At(0, 0))
	}
	// The Quest texture: 248-byte descriptor, raw ASTC 8x8 (38 x 28 blocks).
	qd := h.file(byPart["quest/"+texTypeQuestDescriptor+"/"+tex].SHA256)
	qp := h.file(byPart["quest/"+texTypeQuestPayload+"/"+tex].SHA256)
	if len(qd) != 248 || len(qp) != 38*28*16 || le.Uint32(qd[244:]) != uint32(len(qp)) {
		t.Fatalf("Quest texture: descriptor %d bytes, payload %d", len(qd), len(qp))
	}
	// The icon is 128x128.
	id := h.file(byPart["pc/"+texTypePCDescriptor+"/"+icon].SHA256)
	if le.Uint32(id[192+4:]) != 128 || le.Uint32(id[192+8:]) != 128 {
		t.Fatalf("icon %dx%d", le.Uint32(id[192+4:]), le.Uint32(id[192+8:]))
	}
	// The item spec EVR-Runtime appends to the catalog.
	var spec map[string]any
	_ = json.Unmarshal(h.file(byPart["/"+atlasCDNItemType+"/"+symHex(internal)].SHA256), &spec)
	if spec["template"] != "rwd_decal_ramen_a" || spec["internal_name"] != internal || spec["display_name"] != "Midnight Fox" ||
		spec["rarity"] != "3a5ec345159d921d" || spec["texture"] != tex || spec["thumbnail"] != icon {
		t.Fatalf("spec %v", spec)
	}
	// The preview is served as a PNG.
	resp, _ := http.Get(h.srv.URL + a["preview_url"].(string))
	if resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("preview content type %q", resp.Header.Get("Content-Type"))
	}
	// Same name twice: refused.
	h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", map[string]any{
		"kind": "decal", "name": "Midnight Fox", "rarity": "epic", "image_sha256": artSHA, "thumbnail_sha256": thumbSHA,
	}, http.StatusConflict)
}

func TestAssetSite_ColourItemsAndValidation(t *testing.T) {
	h := newSiteHarness(t)
	c := h.client("1")
	a := h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", map[string]any{
		"kind": "tint", "name": "Sunset", "rarity": "epic", "colors": [][3]float32{{1, 0.5, 0}, {0.2, 0, 0.6}},
	}, http.StatusOK)
	if a["preview_url"] == "" || a["item"].(map[string]any)["template"] != "tint_neutral_a_default" {
		t.Fatalf("tint %v", a)
	}
	var spec map[string]any
	for _, e := range h.guildIndex(sitePlayer).Entries {
		if e.Type == atlasCDNItemType {
			_ = json.Unmarshal(h.file(e.SHA256), &spec)
		}
	}
	if cs, _ := spec["colors"].([]any); len(cs) != 2 || spec["texture"] != nil {
		t.Fatalf("tint spec %v", spec)
	}
	for _, bad := range []map[string]any{
		{"kind": "tint", "name": "x", "rarity": "epic", "colors": [][3]float32{{1, 0, 0}}},                         // one colour
		{"kind": "emissive", "name": "x", "rarity": "nope", "colors": [][3]float32{{1, 0, 0}}},                     // rarity
		{"kind": "decal", "name": "x", "rarity": "epic"},                                                           // no art
		{"kind": "hat", "name": "x", "rarity": "epic"},                                                             // kind
		{"kind": "emissive", "name": strings.Repeat("x", 64), "rarity": "epic", "colors": [][3]float32{{1, 0, 0}}}, // long
		{"kind": "emissive", "name": "x", "rarity": "epic", "colors": [][3]float32{{2, 0, 0}}},                     // channel
	} {
		h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", bad, http.StatusBadRequest)
	}
	// Not a PNG.
	junk := h.uploadPNG(c, siteGuildA, []byte("not a png at all"))
	h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/poster", map[string]any{"image_sha256": junk}, http.StatusBadRequest)
}

func TestAssetSite_LobbyPosterIsItsOwnTexture(t *testing.T) {
	h := newSiteHarness(t)
	c := h.client("1")
	sha := h.uploadPNG(c, siteGuildA, testPNG(1000, 1000, color.NRGBA{200, 30, 60, 255}))
	a := h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/poster", map[string]any{"image_sha256": sha, "title": "Season 1"}, http.StatusOK)
	if a["conversion"].(map[string]any)["pc"] != "b8g8r8a8_srgb 2048x1024" {
		t.Fatalf("poster conversion %v", a["conversion"])
	}
	names := map[string]bool{}
	for _, e := range h.guildIndex(sitePlayer).Entries {
		names[e.Name] = true
	}
	if !names[symHex(assetLobbyPoster)] || symHex(assetLobbyPoster) != "85c8a8ec5d6c774a" {
		t.Fatalf("poster not under evr_lobby_poster (%s): %v", symHex(assetLobbyPoster), names)
	}
	// Neither UPDATE card texture is touched.
	for _, card := range []string{"86300ac728482baf", "4bc2590a55dc5b9e"} {
		if names[card] {
			t.Fatalf("index serves the UPDATE card texture %s", card)
		}
	}
	// A second poster replaces the first (one asset per guild).
	h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/poster", map[string]any{"image_sha256": sha, "title": "Season 2"}, http.StatusOK)
	list := h.call(c, http.MethodGet, "guilds/"+siteGuildA+"/assets", nil, http.StatusOK)
	if own := list["own"].([]any); len(own) != 1 || own[0].(map[string]any)["title"] != "Season 2" {
		t.Fatalf("own after replace: %v", own)
	}
}

func TestAssetSite_SharingAcrossGuildsAndGrants(t *testing.T) {
	h := newSiteHarness(t)
	a, b := h.client("1"), h.client("2")
	art := h.uploadPNG(a, siteGuildA, testPNG(64, 64, color.NRGBA{0, 200, 0, 255}))
	created := h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", map[string]any{
		"kind": "tag", "name": "Lounge Tag", "rarity": "superb", "image_sha256": art, "thumbnail_sha256": art,
	}, http.StatusOK)
	id := created["asset_id"].(string)
	// Not shared yet: guild B cannot see or add it.
	if cat := h.call(b, http.MethodGet, "guilds/"+siteGuildB+"/assets", nil, http.StatusOK)["catalog"].([]any); len(cat) != 0 {
		t.Fatalf("B sees an unshared asset: %v", cat)
	}
	h.call(b, http.MethodPost, "guilds/"+siteGuildB+"/catalog/"+id, map[string]any{"added": true}, http.StatusNotFound)
	// B cannot share or delete A's asset.
	h.call(b, http.MethodPost, "guilds/"+siteGuildB+"/assets/"+id+"/share", map[string]any{"shared": true}, http.StatusNotFound)
	h.call(b, http.MethodDelete, "guilds/"+siteGuildB+"/assets/"+id, nil, http.StatusNotFound)

	h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/assets/"+id+"/share", map[string]any{"shared": true}, http.StatusOK)
	cat := h.call(b, http.MethodGet, "guilds/"+siteGuildB+"/assets", nil, http.StatusOK)["catalog"].([]any)
	if len(cat) != 1 || cat[0].(map[string]any)["owner_guild"] != "Echo Lounge" || cat[0].(map[string]any)["added"] != false {
		t.Fatalf("B catalog: %v", cat)
	}
	inIndex := func(player string) bool {
		for _, e := range h.guildIndex(player).Entries {
			if e.Asset == id {
				return true
			}
		}
		return false
	}
	if inIndex(siteOtherM) {
		t.Fatal("B's index has A's item before B added it")
	}
	h.call(b, http.MethodPost, "guilds/"+siteGuildB+"/catalog/"+id, map[string]any{"added": true}, http.StatusOK)
	if !inIndex(siteOtherM) {
		t.Fatal("B's index lacks the added item")
	}

	// Grants: A gives the item to its member; B cannot grant to a non-member of B.
	internal := created["item"].(map[string]any)["internal_name"].(string)
	members := h.call(a, http.MethodGet, "guilds/"+siteGuildA+"/members?q=play", nil, http.StatusOK)["members"].([]any)
	if len(members) != 1 {
		t.Fatalf("members %v", members)
	}
	g := h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/assets/"+id+"/grants", map[string]any{"user_id": sitePlayer, "name": "player", "owned": true}, http.StatusOK)
	if len(g["grants"].([]any)) != 1 || !h.dir.owned[sitePlayer][internal] {
		t.Fatalf("grant: %v owned=%v", g, h.dir.owned)
	}
	h.call(b, http.MethodPost, "guilds/"+siteGuildB+"/assets/"+id+"/grants", map[string]any{"user_id": sitePlayer, "owned": true}, http.StatusBadRequest)
	h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/assets/"+id+"/grants", map[string]any{"user_id": sitePlayer, "owned": false}, http.StatusOK)
	if h.dir.owned[sitePlayer][internal] {
		t.Fatal("grant not taken back")
	}

	// Removing from B, then deleting in A.
	h.call(b, http.MethodPost, "guilds/"+siteGuildB+"/catalog/"+id, map[string]any{"added": false}, http.StatusOK)
	if inIndex(siteOtherM) {
		t.Fatal("B's index still has the removed item")
	}
	h.call(a, http.MethodDelete, "guilds/"+siteGuildA+"/assets/"+id, nil, http.StatusNoContent)
	if inIndex(sitePlayer) {
		t.Fatal("A's index still has the deleted item")
	}
	// The site's own index view verifies.
	if v := h.call(a, http.MethodGet, "guilds/"+siteGuildA+"/index", nil, http.StatusOK); v["signature_ok"] != true {
		t.Fatalf("site index view: %v", v)
	}
}

func TestAssetSite_DevLoginOnlyFromLoopbackWhenEnabled(t *testing.T) {
	h := newSiteHarness(t)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := c.Get(h.srv.URL + assetSitePrefix + "auth/dev?discord_id=1")
	if resp.StatusCode != http.StatusFound || len(resp.Cookies()) == 0 {
		t.Fatalf("dev login from loopback: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+assetSitePrefix+"auth/dev?discord_id=1", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, _ = c.Do(req)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dev login through a proxy: %d", resp.StatusCode)
	}
	// Cloudflare Tunnel: cloudflared connects from loopback; its headers must still refuse the dev login.
	req, _ = http.NewRequest(http.MethodGet, h.srv.URL+assetSitePrefix+"auth/dev?discord_id=1", nil)
	req.Header.Set("Cf-Connecting-Ip", "203.0.113.9")
	resp, _ = c.Do(req)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dev login through a Cloudflare tunnel: %d", resp.StatusCode)
	}
	off := &AssetSite{devLogin: false}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, assetSitePrefix+"auth/dev?discord_id=1", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	off.dev(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("dev login when disabled: %d", rec.Code)
	}
}

func TestAssetSite_StaticPages(t *testing.T) {
	h := newSiteHarness(t)
	for _, p := range []string{"", "app.js", "app.css", "icon.svg"} {
		resp, err := http.Get(h.srv.URL + assetSitePrefix + p)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%q: %v %v", p, err, resp)
		}
	}
	resp, _ := http.Get(h.srv.URL + assetSitePrefix + "nope.txt")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing page: %d", resp.StatusCode)
	}
}

func TestTextureFit(t *testing.T) {
	src, _ := decodePNG(testPNG(1000, 1000, color.NRGBA{0, 0, 0, 255}))
	if b := fitImage(src, texFit{W: 2048, H: 1024, Cover: true}).Bounds(); b.Dx() != 2048 || b.Dy() != 1024 {
		t.Fatalf("cover %v", b)
	}
	if b := fitImage(src, texFit{Max: 512}).Bounds(); b.Dx() != 512 || b.Dy() != 512 {
		t.Fatalf("max %v", b)
	}
	wide, _ := decodePNG(testPNG(400, 100, color.NRGBA{0, 0, 0, 255}))
	c := fitImage(wide, texFit{W: 128, H: 128})
	if c.Bounds().Dx() != 128 || c.NRGBAAt(64, 0).A != 0 || c.NRGBAAt(64, 64).A != 255 {
		t.Fatal("contain should letterbox on transparent")
	}
	if _, err := decodePNG([]byte("nope")); err == nil {
		t.Fatal("decodePNG accepted junk")
	}
}

func TestASTCSolidBlocks(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 9, 8))
	for i := 0; i < len(img.Pix); i += 4 {
		copy(img.Pix[i:], []byte{255, 0, 0, 255})
	}
	b := astcSolidBlocks(img)
	if len(b) != 2*16 || binary.LittleEndian.Uint64(b) != 0xFFFFFFFFFFFFFDFC || binary.LittleEndian.Uint16(b[8:]) != 0xFFFF || binary.LittleEndian.Uint16(b[10:]) != 0 {
		t.Fatalf("blocks %x", b)
	}
}

func TestASTCEncWhenConfigured(t *testing.T) {
	exe := os.Getenv(astcencEnv)
	if exe == "" {
		t.Skip(astcencEnv + " not set")
	}
	img, _ := decodePNG(testPNG(100, 60, color.NRGBA{10, 200, 30, 255}))
	q := EncodeQuestTexture(context.Background(), img, exe)
	if q.Encoder != "astcenc" || len(q.Payload) != 13*8*16 {
		t.Fatalf("astcenc: encoder %s, %d bytes", q.Encoder, len(q.Payload))
	}
}

func TestApplyRuntimeLobbyPoster(t *testing.T) {
	var bp map[string]any
	if err := json.Unmarshal([]byte(evr.DefaultActiveBattlePassSeasonConfigResource), &bp); err != nil {
		t.Fatal(err)
	}
	if !applyRuntimeLobbyPoster(bp) {
		t.Fatal("stock battle pass config not rewritten")
	}
	m := bp["marketing"].(map[string]any)
	if m["lobby_poster_start_texture"] != "evr_lobby_poster" || m["lobby_poster_upsell_texture"] != "evr_lobby_poster" {
		t.Fatalf("marketing %v", m)
	}
	// Store posters (another texture) and the main menu's UPDATE card are left alone.
	store := map[string]any{"marketing": map[string]any{"lobby_poster_start_texture": "ui_menu_splash_screen_poster_a_shutdown_clr"}}
	menu := map[string]any{"news": map[string]any{"sentiment": map[string]any{"texture": "ui_mnu_news_latest"}}}
	if applyRuntimeLobbyPoster(store) || applyRuntimeLobbyPoster(menu) {
		t.Fatal("rewrote a config it should not")
	}
}

// TestAssetSiteDevServe serves the website with the fake directory for a manual look in a browser:
//
//	EVR_ASSETS_DEV_SERVE=127.0.0.1:7361 go test ./server/ -run TestAssetSiteDevServe -timeout 0
//
// then open http://127.0.0.1:7361/evr/assets/auth/dev?discord_id=1 (manager of "Echo Lounge"; 2 = "Echo Masters").
// Files go to EVR_ASSETS_DEV_ROOT (default: a temp dir). Skipped unless the variable is set.
func TestAssetSiteDevServe(t *testing.T) {
	addr := os.Getenv("EVR_ASSETS_DEV_SERVE")
	if addr == "" {
		t.Skip("EVR_ASSETS_DEV_SERVE not set")
	}
	root := os.Getenv("EVR_ASSETS_DEV_ROOT")
	if root == "" {
		root = t.TempDir()
	}
	_, key, _ := ed25519.GenerateKey(nil)
	store := newMemCDNStore()
	auth := fakeCDNAuth{admins: map[string][]string{}, active: map[string]string{sitePlayer: siteGuildA, siteOtherM: siteGuildB, siteManager: siteGuildA}}
	logger := NewRuntimeGoLogger(loggerForTest(t))
	cdn := NewAtlasCDN(root, key, store, auth, logger)
	site := NewAssetSite(cdn, newFakeAssetDirectory(), fakeOAuth{}, []byte("dev-session-key"), true, os.Getenv(astcencEnv), logger)
	mux := http.NewServeMux()
	mux.Handle(atlasCDNPrefix, cdn)
	mux.Handle(assetSitePrefix, site)
	t.Logf("serving http://%s%s (sign in: %sauth/dev?discord_id=1)", addr, assetSitePrefix, assetSitePrefix)
	if err := http.ListenAndServe(addr, mux); err != nil {
		t.Fatal(err)
	}
}

func TestAssetSite_StockCatalogueAndGrants(t *testing.T) {
	h := newSiteHarness(t)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "icons"), 0o755)
	os.WriteFile(filepath.Join(dir, "icons", "00000000000000aa.png"), []byte("PNG fake"), 0o644)
	os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(`[
		{"name":"rwd_tag_0054","display_name":"Tag 54","kind":"tag","rarity":"epic","icon":"00000000000000aa"},
		{"name":"rwd_tag_s1_vrml_s1_finalist","display_name":"VRML Finalist","kind":"tag","rarity":"legendary"},
		{"name":"decal_default","display_name":"Default","kind":"decal","rarity":"default"},
		{"name":"rwd_xp_boost_a","display_name":"XP","kind":"xp","rarity":"default"}]`), 0o644)
	c, err := loadStockCatalog(dir, func(n string) bool { return n == "decal_default" })
	if err != nil {
		t.Fatal(err)
	}
	h.site.stock = c
	a := h.client("1")
	r := h.call(a, http.MethodGet, "guilds/"+siteGuildA+"/stock", nil, http.StatusOK)
	items := r["items"].([]any)
	if len(items) != 3+len(releaseStockItems) { // xp is not a cosmetic; the release chassis join the game's items
		t.Fatalf("items %v", items)
	}
	why, rarity := map[string]any{}, map[string]any{}
	for _, it := range items {
		m := it.(map[string]any)
		why[m["name"].(string)] = m["grantable"]
		rarity[m["name"].(string)] = m["rarity"]
	}
	if why["rwd_tag_0054"] != true || why["rwd_tag_s1_vrml_s1_finalist"] != false || why["decal_default"] != false {
		t.Fatalf("grantable %v", why)
	}
	if why["rwd_chassis_le2_delta_a"] != true || why["rwd_chassis_le1_jack_a"] != true || rarity["rwd_chassis_le1_jack_a"] != "story" {
		t.Fatalf("release chassis %v %v", why, rarity)
	}
	give := map[string]any{"user_id": sitePlayer, "discord_id": "3", "name": "player", "owned": true}
	h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/stock/rwd_tag_0054/grants", give, http.StatusOK)
	if !h.dir.owned[sitePlayer]["rwd_tag_0054"] {
		t.Fatal("stock grant did not reach the wallet")
	}
	h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/stock/rwd_chassis_le2_delta_a/grants", give, http.StatusOK)
	if !h.dir.owned[sitePlayer]["rwd_chassis_le2_delta_a"] {
		t.Fatal("release chassis grant did not reach the wallet")
	}
	h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/stock/rwd_tag_s1_vrml_s1_finalist/grants", give, http.StatusForbidden)
	h.call(a, http.MethodPost, "guilds/"+siteGuildA+"/stock/nope/grants", give, http.StatusNotFound)
	r = h.call(a, http.MethodGet, "guilds/"+siteGuildA+"/stock", nil, http.StatusOK)
	if g := r["grants"].(map[string]any)["rwd_tag_0054"].([]any); len(g) != 1 {
		t.Fatalf("grants %v", r["grants"])
	}
	// another guild's manager can't give to guild A's players through guild A
	b := h.client("2")
	h.call(b, http.MethodPost, "guilds/"+siteGuildA+"/stock/rwd_tag_0054/grants", give, http.StatusForbidden)
	resp, err := http.Get(h.srv.URL + assetSitePrefix + "stock/icons/00000000000000aa.png")
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("icon: %v %v", err, resp)
	}
	if resp, _ := http.Get(h.srv.URL + assetSitePrefix + "stock/icons/..%2fcatalog.json"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("icon path escape: %d", resp.StatusCode)
	}
}

func TestColourItemIcon_Shapes(t *testing.T) {
	px := func(b []byte, x, y int) color.NRGBA {
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
	}
	tint := colourItemIcon("tint", [][3]float32{{0.282, 0.106, 0.322}, {0.773, 0.722, 0.133}})
	if c := px(tint, 30, 30); c != (color.NRGBA{197, 184, 34, 255}) { // stock tint_neutral_b_default's fill
		t.Fatalf("tint fill %v", c)
	}
	if c := px(tint, 110, 110); c != (color.NRGBA{72, 27, 82, 255}) { // and its corner
		t.Fatalf("tint corner %v", c)
	}
	if c := px(tint, 0, 0); c.A != 0 {
		t.Fatalf("rounded corner %v", c)
	}
	em := colourItemIconStyle("emissive", emissiveStyleClassic, [][3]float32{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}})
	if a, b := px(em, 10, 64), px(em, 120, 64); a != (color.NRGBA{255, 0, 0, 255}) || b != (color.NRGBA{0, 0, 255, 255}) {
		t.Fatalf("emissive ends %v %v", a, b)
	}
	sp := colourItemIcon("emissive", [][3]float32{{1, 0, 0}, {0, 0, 1}}) // default: the newer splat look
	if a, b := px(sp, 10, 10), px(sp, 10, 120); a != (color.NRGBA{255, 0, 0, 255}) || b != (color.NRGBA{0, 0, 255, 255}) {
		t.Fatalf("splat gradient ends %v %v", a, b)
	}
	if c := px(sp, 94, 28); c.G < 200 || c.B < 200 {
		t.Fatalf("no white splat in the top-right: %v", c)
	}
	if c := px(colourItemIcon("emissive", [][3]float32{{0, 1, 0}}), 94, 28); c != (color.NRGBA{0, 255, 0, 255}) {
		t.Fatalf("one-colour emissives are plain tiles: %v", c)
	}
}

func TestAssetSite_PatternArtStaysUNORM(t *testing.T) {
	if e := EncodePCTexture(image.NewNRGBA(image.Rect(0, 0, 8, 8)), false); binary.LittleEndian.Uint32(e.Descriptor[216:]) != 87 {
		t.Fatal("pattern art must stay B8G8R8A8_UNORM like the stock BC1_UNORM patterns")
	}
	if e := EncodePCTexture(image.NewNRGBA(image.Rect(0, 0, 8, 8)), true); binary.LittleEndian.Uint32(e.Descriptor[216:]) != 91 ||
		binary.LittleEndian.Uint32(e.Payload[128:]) != 91 {
		t.Fatal("icons, decals, tags and posters are B8G8R8A8_UNORM_SRGB")
	}
}

// TestColourItemIcon_MatchesStock compares the generated icon of every stock tint and emissive (their own colours,
// from the game's item list) with the game's icon. Opt-in: EVR_STOCK_CATALOG (stockcat output) and EVR_ITEM_LIST
// (the CR15NetRewardItemCR file, e.g. EchoVR-Cosmetics-Editor/Data/0x43934c379cf1e366_original).
func TestColourItemIcon_MatchesStock(t *testing.T) {
	dir, listPath := os.Getenv("EVR_STOCK_CATALOG"), os.Getenv("EVR_ITEM_LIST")
	if dir == "" || listPath == "" {
		t.Skip("EVR_STOCK_CATALOG / EVR_ITEM_LIST not set")
	}
	list, err := os.ReadFile(listPath)
	if err != nil {
		t.Fatal(err)
	}
	var cat []stockItem
	b, _ := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err := json.Unmarshal(b, &cat); err != nil {
		t.Fatal(err)
	}
	icons := map[string]string{}
	for _, it := range cat {
		icons[it.Name] = it.Icon
	}
	le := binary.LittleEndian
	n := int(le.Uint64(list[40:]))
	at := 56 + n*664
	var worstTint, worstEm float64
	count := 0
	for i := 0; i < n; i++ {
		e := list[56+i*664 : 56+(i+1)*664]
		img, oth := int(le.Uint64(e[440:])), int(le.Uint64(e[496:]))
		name := string(bytes.TrimRight(e[40:104], "\x00"))
		if j := bytes.IndexByte(e[40:104], 0); j >= 0 {
			name = string(e[40 : 40+j])
		}
		other := list[at+img : at+img+oth]
		at += img + oth
		kind := ""
		switch {
		case strings.HasPrefix(name, "tint_") || strings.HasPrefix(name, "rwd_tint_"):
			kind = "tint"
		case strings.HasPrefix(name, "rwd_emissive_"):
			kind = "emissive"
		}
		if kind == "" || oth == 0 || oth%12 != 0 || icons[name] == "" || name == "tint_chassis_default" {
			continue
		}
		var cols [][3]float32
		for k := 0; k < oth; k += 12 {
			cols = append(cols, [3]float32{math.Float32frombits(le.Uint32(other[k:])), math.Float32frombits(le.Uint32(other[k+4:])), math.Float32frombits(le.Uint32(other[k+8:]))})
		}
		stockPNG, err := os.ReadFile(filepath.Join(dir, "icons", icons[name]+".png"))
		if err != nil {
			continue
		}
		stock, _ := png.Decode(bytes.NewReader(stockPNG))
		diff := func(style string, cols [][3]float32) float64 {
			gen, _ := png.Decode(bytes.NewReader(colourItemIconStyle(kind, style, cols)))
			var sum float64
			for y := 0; y < 128; y++ {
				for x := 0; x < 128; x++ {
					a, g := color.NRGBAModel.Convert(stock.At(x, y)).(color.NRGBA), color.NRGBAModel.Convert(gen.At(x, y)).(color.NRGBA)
					sum += (math.Abs(float64(a.R)-float64(g.R)) + math.Abs(float64(a.G)-float64(g.G)) + math.Abs(float64(a.B)-float64(g.B))) / 3 * float64(a.A) / 255
				}
			}
			return sum / (128 * 128)
		}
		rev := slices.Clone(cols)
		slices.Reverse(rev)
		styles := []string{""}
		if kind == "emissive" {
			styles = []string{emissiveStyleClassic, emissiveStyleSplat}
		}
		best := math.Inf(1)
		line := fmt.Sprintf("%-28s %-8s %d colours ", name, kind, len(cols))
		for _, st := range styles {
			m, r := diff(st, cols), diff(st, rev)
			best = math.Min(best, math.Min(m, r))
			line += fmt.Sprintf(" %s %.1f (reversed %.1f)", cmp.Or(st, "tint"), m, r)
			if out := os.Getenv("EVR_THUMB_OUT"); out != "" {
				_ = os.MkdirAll(out, 0o755)
				_ = os.WriteFile(filepath.Join(out, name+"."+cmp.Or(st, "tint")+".png"), colourItemIconStyle(kind, st, cols), 0o644)
			}
		}
		count++
		t.Log(line)
		if kind == "tint" {
			worstTint = math.Max(worstTint, best)
		} else {
			worstEm = math.Max(worstEm, best)
		}
	}
	t.Logf("%d items; worst tint %.1f, worst emissive %.1f", count, worstTint, worstEm)
}

func TestAssetSite_StockFixes(t *testing.T) {
	h := newSiteHarness(t)
	ctx := context.Background()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "icons"), 0o755)
	stub := colourItemIcon("tint", [][3]float32{{0, 0, 0}, {0.2, 0.2, 0.2}}) // any picture two names share
	for _, n := range []string{"00000000000000a1", "00000000000000a2"} {
		os.WriteFile(filepath.Join(dir, "icons", n+".png"), stub, 0o644)
	}
	os.WriteFile(filepath.Join(dir, "icons", "00000000000000b1.png"), []byte("a real icon"), 0o644)
	os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(`[
		{"name":"rwd_emissive_0017","display_name":"S7? Lancer","kind":"emissive","rarity":"epic","icon":"00000000000000a1","colors":[[1,0.3,0.1],[0,0.7,0.8]]},
		{"name":"rwd_emissive_0038","display_name":"?? Springtime","kind":"emissive","rarity":"epic","icon":"00000000000000a2","colors":[[1,0,0]]},
		{"name":"rwd_emissive_0021","display_name":"Store 5? Borealis","kind":"emissive","rarity":"epic","icon":"00000000000000b1","colors":[[1,0,0]]},
		{"name":"rwd_tag_0054","display_name":"Tag 54","kind":"tag","rarity":"epic","icon":"00000000000000b1"}]`), 0o644)
	c, err := loadStockCatalog(dir, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	h.site.stock = c
	if it, _ := c.item("rwd_emissive_0017"); it.DisplayName != "Lancer" || it.GameName != "S7? Lancer" || !it.Stub {
		t.Fatalf("lancer %+v", it)
	}
	if it, _ := c.item("rwd_emissive_0021"); it.DisplayName != "Borealis" || it.Stub {
		t.Fatalf("borealis %+v", it)
	}
	h.site.applyStockFixes(ctx, true)
	serial, _ := h.store.Serial(ctx)
	env, err := h.cdn.signedIndex(ctx, siteGuildA)
	if err != nil {
		t.Fatal(err)
	}
	var idx cdnIndex
	json.Unmarshal([]byte(env.Index), &idx)
	got := map[string]cdnIndexEntry{}
	for _, e := range idx.Entries {
		if e.Kind != stockFixKind || e.Platform != "pc" {
			t.Fatalf("entry %+v", e)
		}
		got[e.Type+"/"+e.Name] = e
	}
	// 3 renames, 2 STUB icons (descriptor + payload each); the tag needs nothing
	if len(idx.Entries) != 7 {
		t.Fatalf("entries %+v", idx.Entries)
	}
	spec, _ := h.cdn.readFile(got[atlasCDNStockFixType+"/"+symHex("rwd_emissive_0017")].SHA256, 1<<10)
	if string(spec) != `{"display_name":"Lancer","internal_name":"rwd_emissive_0017"}` {
		t.Fatalf("spec %s", spec)
	}
	desc, _ := h.cdn.readFile(got[texTypePCDescriptor+"/00000000000000a1"].SHA256, 1<<10)
	if len(desc) < 220 || binary.LittleEndian.Uint32(desc[216:]) != 91 {
		t.Fatal("STUB icon fix is not a B8G8R8A8_UNORM_SRGB texture under the stock icon's name")
	}
	if _, ok := got[texTypePCPayload+"/00000000000000b1"]; ok {
		t.Fatal("a real icon was replaced")
	}
	// the site shows the drawn icon, and a second boot changes nothing
	resp, err := http.Get(h.srv.URL + assetSitePrefix + "stock/icons/00000000000000a1.png")
	if err != nil {
		t.Fatal(err)
	}
	body := new(bytes.Buffer)
	body.ReadFrom(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(body.Bytes(), colourItemIcon("emissive", [][3]float32{{1, 0.3, 0.1}, {0, 0.7, 0.8}})) {
		t.Fatal("site icon is not the drawn one")
	}
	h.site.applyStockFixes(ctx, true)
	if s, _ := h.store.Serial(ctx); s != serial {
		t.Fatalf("unchanged fixes bumped the serial %d -> %d", serial, s)
	}
	h.site.applyStockFixes(ctx, false)
	env, _ = h.cdn.signedIndex(ctx, siteGuildA)
	json.Unmarshal([]byte(env.Index), &idx)
	if len(idx.Entries) != 0 {
		t.Fatalf("turned off, still %d entries", len(idx.Entries))
	}
}

func TestStockNames(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(`[
		{"name":"rwd_tint_0026","display_name":"rwd_tint_0026","kind":"tint","rarity":"superb"},
		{"name":"rwd_tint_0027","display_name":"rwd_tint_0027","kind":"tint","rarity":"superb"}]`), 0o644)
	c, err := loadStockCatalog(dir, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"rwd_tint_0026": "Royal Jade", "rwd_tint_0027": "Mirage"} {
		if it, _ := c.item(name); it.DisplayName != want || it.GameName != name {
			t.Fatalf("%s: %+v", name, it)
		}
	}
}

func TestCleanStockName(t *testing.T) {
	for in, want := range map[string]string{"S7? Lancer": "Lancer", "Store 5? Borealis": "Borealis", "?? Dawn": "Dawn",
		"Store 4? Halloween": "Halloween", "Brimstone": "Brimstone", "??": "??", "What?": "What?"} {
		if got := cleanStockName(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestAssetSite_BannerMedalPipAndEveryone(t *testing.T) {
	h := newSiteHarness(t)
	t.Cleanup(func() { setEveryoneCosmetics(nil) })
	c := h.client("1")
	art := h.uploadPNG(c, siteGuildA, noisyPNG(300, 220))
	thumb := h.uploadPNG(c, siteGuildA, testPNG(128, 128, color.NRGBA{0, 120, 255, 255}))
	for kind, want := range map[string]string{"banner": "1024x2048", "medal": "512x512", "pip": "1024x512"} {
		a := h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", map[string]any{
			"kind": kind, "name": "Test " + kind, "rarity": "epic", "image_sha256": art, "thumbnail_sha256": thumb,
		}, http.StatusOK)
		item := a["item"].(map[string]any)
		if a["conversion"].(map[string]any)["pc"] != "b8g8r8a8_srgb "+want || item["template"] != assetKinds[kind].Template ||
			!strings.HasPrefix(item["internal_name"].(string), "rwd_"+kind+"_g") {
			t.Fatalf("%s: %v", kind, a)
		}
	}
	// "everyone has it": a default cosmetic in both modes, until turned off or deleted
	a := h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/cosmetics", map[string]any{
		"kind": "tint", "name": "For All", "rarity": "fine", "colors": [][3]float32{{1, 0, 0}, {0, 0, 1}}, "everyone": true,
	}, http.StatusOK)
	name := a["item"].(map[string]any)["internal_name"].(string)
	if d := cosmeticDefaults(false); !d["arena"][name] || !d["combat"][name] {
		t.Fatal("everyone-owned item is not a default cosmetic")
	}
	id := a["asset_id"].(string)
	h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/assets/"+id+"/everyone", map[string]any{"everyone": false}, http.StatusOK)
	if cosmeticDefaults(false)["arena"][name] {
		t.Fatal("turned off, still a default")
	}
	h.call(c, http.MethodPost, "guilds/"+siteGuildA+"/assets/"+id+"/everyone", map[string]any{"everyone": true}, http.StatusOK)
	h.call(c, http.MethodDelete, "guilds/"+siteGuildA+"/assets/"+id, nil, http.StatusNoContent)
	if cosmeticDefaults(false)["arena"][name] {
		t.Fatal("deleted, still a default")
	}
	// players in game got their profile again each time: create, off, on, delete
	if h.dir.refreshedAll != 4 {
		t.Fatalf("profiles refreshed %d times, want 4", h.dir.refreshedAll)
	}
	// another guild's manager can't make guild A's item everyone's
	h.call(h.client("2"), http.MethodPost, "guilds/"+siteGuildA+"/assets/"+id+"/everyone", map[string]any{"everyone": true}, http.StatusForbidden)
}
