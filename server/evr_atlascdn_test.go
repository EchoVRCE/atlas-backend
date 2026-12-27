package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	cdnGuildA = "11111111-1111-4111-8111-111111111111"
	cdnGuildB = "22222222-2222-4222-8222-222222222222"
	cdnTypeA  = "beac1969cb7b8861" // any 16-hex symbols
	cdnTypeB  = "8f1fb5a4c19e3b12"
	cdnName   = "0123456789abcdef"
)

type memCDNStore struct {
	mu     sync.Mutex
	assets map[string]CDNAsset
	allow  map[string]CDNAllow
	serial int64
}

func newMemCDNStore() *memCDNStore {
	return &memCDNStore{assets: map[string]CDNAsset{}, allow: map[string]CDNAllow{}}
}

func (s *memCDNStore) Assets(context.Context) ([]CDNAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []CDNAsset{}
	for _, a := range s.assets {
		out = append(out, a)
	}
	return out, nil
}
func (s *memCDNStore) Asset(_ context.Context, id string) (*CDNAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.assets[id]; ok {
		return &a, nil
	}
	return nil, nil
}
func (s *memCDNStore) PutAsset(_ context.Context, a CDNAsset) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.assets[a.AssetID] = a
	return nil
}
func (s *memCDNStore) DeleteAsset(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.assets, id)
	return nil
}
func (s *memCDNStore) Allow(_ context.Context, g string) (CDNAllow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.allow[g]; ok {
		return a, nil
	}
	return CDNAllow{GuildID: g, Guilds: []string{}, Assets: []string{}}, nil
}
func (s *memCDNStore) PutAllow(_ context.Context, a CDNAllow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allow[a.GuildID] = a
	return nil
}
func (s *memCDNStore) Serial(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serial, nil
}
func (s *memCDNStore) BumpSerial(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serial++
	return nil
}

// fakeCDNAuth: the Bearer token is the user id. admins maps user -> guilds it administers ("*" = global).
type fakeCDNAuth struct {
	admins map[string][]string
	active map[string]string
}

func (a fakeCDNAuth) User(r *http.Request) (string, bool) {
	t := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return t, t != "" && t != r.Header.Get("Authorization")
}
func (a fakeCDNAuth) IsAdmin(_ context.Context, userID, guildID string) bool {
	for _, g := range a.admins[userID] {
		if g == "*" || g == guildID {
			return true
		}
	}
	return false
}
func (a fakeCDNAuth) ActiveGuild(_ context.Context, userID string) (string, error) {
	return a.active[userID], nil
}

type cdnHarness struct {
	t     *testing.T
	cdn   *AtlasCDN
	store *memCDNStore
	key   ed25519.PrivateKey
}

func newCDNHarness(t *testing.T) *cdnHarness {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(nil)
	store := newMemCDNStore()
	auth := fakeCDNAuth{
		admins: map[string][]string{"adminA": {cdnGuildA}, "adminB": {cdnGuildB}, "op": {"*"}},
		active: map[string]string{"playerA": cdnGuildA, "playerB": cdnGuildB, "adminA": cdnGuildA},
	}
	return &cdnHarness{t: t, cdn: NewAtlasCDN(t.TempDir(), key, store, auth, NewRuntimeGoLogger(loggerForTest(t))), store: store, key: key}
}

func (h *cdnHarness) do(method, path, user string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://atlas"+path, bytes.NewReader(body))
	if user != "" {
		req.Header.Set("Authorization", "Bearer "+user)
	}
	rec := httptest.NewRecorder()
	h.cdn.ServeHTTP(rec, req)
	return rec
}

// upload sends data in chunks of at most chunk bytes and returns its sha256.
func (h *cdnHarness) upload(user, guild string, data []byte, chunk int) string {
	h.t.Helper()
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	for off := 0; off < len(data); off += chunk {
		end := min(off+chunk, len(data))
		rec := h.do(http.MethodPut, fmt.Sprintf("/evr/cdn/files/%s?guild_id=%s&size=%d&offset=%d", sha, guild, len(data), off), user, data[off:end])
		if rec.Code != http.StatusOK {
			h.t.Fatalf("chunk at %d: %d %s", off, rec.Code, rec.Body.String())
		}
	}
	return sha
}

func pngBytes() []byte { return append(append([]byte{}, pngMagic...), []byte("rest of png")...) }

func (h *cdnHarness) postAsset(user string, req cdnAssetRequest) *httptest.ResponseRecorder {
	b, _ := json.Marshal(req)
	return h.do(http.MethodPost, "/evr/cdn/assets", user, b)
}

func (h *cdnHarness) poster(user, guild, id string) cdnAssetRequest {
	h.t.Helper()
	return h.posterNamed(user, guild, id, cdnName)
}

func (h *cdnHarness) posterNamed(user, guild, id, name string) cdnAssetRequest {
	h.t.Helper()
	preview := h.upload(user, guild, pngBytes(), 4)
	desc := h.upload(user, guild, []byte("descriptor-"+id), 1<<20)
	dds := h.upload(user, guild, bytes.Repeat([]byte(id), 1000), 512)
	return cdnAssetRequest{
		AssetID: id, GuildID: guild, Kind: "poster", Title: "Poster " + id, Description: "d", PreviewSHA256: preview,
		Files: []CDNFile{{Platform: "pc", Type: cdnTypeA, Name: name, SHA256: desc}, {Platform: "pc", Type: cdnTypeB, Name: name, SHA256: dds}},
	}
}

// index fetches the caller's index and verifies its signature with the harness key.
func (h *cdnHarness) index(user string) cdnIndex {
	h.t.Helper()
	rec := h.do(http.MethodGet, "/evr/cdn/index", user, nil)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("index: %d %s", rec.Code, rec.Body.String())
	}
	var wire struct {
		Index string   `json:"index"`
		Sigs  []cdnSig `json:"sigs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		h.t.Fatal(err)
	}
	if len(wire.Sigs) != 1 || wire.Sigs[0].Key != "ATLAS" {
		h.t.Fatalf("sigs = %+v", wire.Sigs)
	}
	sig, _ := base64.StdEncoding.DecodeString(wire.Sigs[0].Sig)
	if !ed25519.Verify(h.key.Public().(ed25519.PublicKey), []byte(wire.Index), sig) {
		h.t.Fatal("index signature does not verify over the exact index bytes")
	}
	var idx cdnIndex
	if err := json.Unmarshal([]byte(wire.Index), &idx); err != nil {
		h.t.Fatal(err)
	}
	return idx
}

func TestAtlasCDN_ChunkedUploadStoresAndServesTheFile(t *testing.T) {
	h := newCDNHarness(t)
	data := bytes.Repeat([]byte("0123456789"), 100_000) // 1 MB, more than one request can carry
	sha := h.upload("adminA", cdnGuildA, data, atlasCDNChunkMax)
	rec := h.do(http.MethodGet, "/evr/cdn/files/"+sha, "", nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), data) {
		t.Fatalf("GET: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	// Uploading it again is complete at once.
	rec = h.do(http.MethodPut, fmt.Sprintf("/evr/cdn/files/%s?guild_id=%s&size=%d&offset=0", sha, cdnGuildA, len(data)), "adminA", data[:10])
	if !strings.Contains(rec.Body.String(), `"complete":true`) {
		t.Errorf("re-upload: %s", rec.Body.String())
	}
}

func TestAtlasCDN_UploadRefusals(t *testing.T) {
	h := newCDNHarness(t)
	data := []byte("hello world")
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	put := func(user, q string, body []byte) int {
		return h.do(http.MethodPut, "/evr/cdn/files/"+sha+"?"+q, user, body).Code
	}
	if c := put("", "guild_id="+cdnGuildA+"&size=11&offset=0", data); c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := put("playerA", "guild_id="+cdnGuildA+"&size=11&offset=0", data); c != http.StatusForbidden {
		t.Errorf("not admin: %d", c)
	}
	if c := put("adminA", "guild_id="+cdnGuildB+"&size=11&offset=0", data); c != http.StatusForbidden {
		t.Errorf("admin of another guild: %d", c)
	}
	if c := put("adminA", fmt.Sprintf("guild_id=%s&size=%d&offset=0", cdnGuildA, atlasCDNMaxFileSize+1), data); c != http.StatusBadRequest {
		t.Errorf("over 32 MiB: %d", c)
	}
	if c := put("adminA", "guild_id="+cdnGuildA+"&size=11&offset=5", data[5:]); c != http.StatusConflict {
		t.Errorf("offset past what was received: %d", c)
	}
	// Wrong bytes for the declared hash are discarded.
	if c := put("adminA", "guild_id="+cdnGuildA+"&size=11&offset=0", []byte("HELLO WORLD")); c != http.StatusUnprocessableEntity {
		t.Errorf("hash mismatch: %d", c)
	}
	if _, err := os.Stat(filepath.Join(h.cdn.root, "files", sha)); err == nil {
		t.Error("a mismatched upload was stored")
	}
	// Bad names never reach the filesystem.
	for _, p := range []string{"/evr/cdn/files/../atlas-cdn-ed25519.seed", "/evr/cdn/files/" + strings.ToUpper(sha), "/evr/cdn/files/" + sha[:63]} {
		if c := h.do(http.MethodGet, p, "", nil).Code; c != http.StatusNotFound {
			t.Errorf("%s: %d", p, c)
		}
	}
}

func TestAtlasCDN_IndexIsGuildScopedAndSigned(t *testing.T) {
	h := newCDNHarness(t)
	if rec := h.postAsset("adminA", h.poster("adminA", cdnGuildA, "eml-poster")); rec.Code != http.StatusOK {
		t.Fatalf("post A: %d %s", rec.Code, rec.Body.String())
	}
	// A different resource name from A's, so allowing A adds entries instead of being collapsed into B's.
	if rec := h.postAsset("adminB", h.posterNamed("adminB", cdnGuildB, "b-poster", "fedcba9876543210")); rec.Code != http.StatusOK {
		t.Fatalf("post B: %d %s", rec.Code, rec.Body.String())
	}

	a := h.index("playerA")
	if a.Schema != 1 || a.GuildID != cdnGuildA || a.Serial != 2 || a.Expires == 0 {
		t.Fatalf("index header: %+v", a)
	}
	if len(a.Entries) != 2 || a.Entries[0].Asset != "eml-poster" || a.Entries[0].ID != "eml-poster/0" || a.Entries[1].ID != "eml-poster/1" {
		t.Fatalf("A sees: %+v", a.Entries)
	}
	if a.Entries[1].Platform != "pc" || a.Entries[1].Size != int64(len("eml-poster")*1000) || a.Entries[0].Kind != "poster" || a.Entries[0].Type != cdnTypeA {
		t.Errorf("entry fields: %+v", a.Entries[1])
	}

	// B allows one of A's assets, then the whole guild, then takes the guild allow back.
	allow := func(user string, req cdnAllowRequest) int {
		b, _ := json.Marshal(req)
		return h.do(http.MethodPost, "/evr/cdn/allow", user, b).Code
	}
	if c := allow("adminA", cdnAllowRequest{GuildID: cdnGuildB, AssetID: "eml-poster", Allowed: true}); c != http.StatusForbidden {
		t.Errorf("A editing B's allow list: %d", c)
	}
	if c := allow("adminB", cdnAllowRequest{GuildID: cdnGuildB, AssetID: "eml-poster", Allowed: true}); c != http.StatusOK {
		t.Fatalf("allow asset: %d", c)
	}
	if b := h.index("playerB"); len(b.Entries) != 4 {
		t.Errorf("B after allowing eml-poster: %d entries", len(b.Entries))
	}
	if c := allow("adminB", cdnAllowRequest{GuildID: cdnGuildB, AssetID: "eml-poster", Allowed: false}); c != http.StatusOK {
		t.Fatal(c)
	}
	if c := allow("adminB", cdnAllowRequest{GuildID: cdnGuildB, SourceGuildID: cdnGuildA, Allowed: true}); c != http.StatusOK {
		t.Fatal(c)
	}
	b := h.index("playerB")
	if len(b.Entries) != 4 || b.Serial != 5 {
		t.Errorf("B after allowing guild A: %d entries, serial %d", len(b.Entries), b.Serial)
	}
	// A is unaffected by B's allow list.
	if a := h.index("playerA"); len(a.Entries) != 2 {
		t.Errorf("A: %d entries", len(a.Entries))
	}
}

func TestAtlasCDN_AssetRules(t *testing.T) {
	h := newCDNHarness(t)
	req := h.poster("adminA", cdnGuildA, "eml-tag")

	if rec := h.postAsset("adminB", req); rec.Code != http.StatusForbidden {
		t.Errorf("admin of another guild: %d", rec.Code)
	}
	bad := req
	bad.Files = []CDNFile{{Type: cdnTypeA, Name: cdnName, SHA256: strings.Repeat("ab", 32)}}
	if rec := h.postAsset("adminA", bad); rec.Code != http.StatusBadRequest {
		t.Errorf("file not uploaded: %d", rec.Code)
	}
	bad = req
	bad.PreviewSHA256 = req.Files[0].SHA256 // not a PNG
	if rec := h.postAsset("adminA", bad); rec.Code != http.StatusBadRequest {
		t.Errorf("preview not a PNG: %d", rec.Code)
	}
	bad = req
	bad.Files = []CDNFile{{Platform: "switch", Type: cdnTypeA, Name: cdnName, SHA256: req.Files[0].SHA256}}
	if rec := h.postAsset("adminA", bad); rec.Code != http.StatusBadRequest {
		t.Errorf("bad platform: %d", rec.Code)
	}
	bad = req
	bad.Kind = "skybox"
	if rec := h.postAsset("adminA", bad); rec.Code != http.StatusBadRequest {
		t.Errorf("bad kind: %d", rec.Code)
	}
	if rec := h.postAsset("adminA", req); rec.Code != http.StatusOK {
		t.Fatalf("valid: %d %s", rec.Code, rec.Body.String())
	}
	// Another guild cannot take over the id, even as its admin.
	steal := req
	steal.GuildID = cdnGuildB
	if rec := h.postAsset("adminB", steal); rec.Code != http.StatusConflict {
		t.Errorf("id takeover: %d", rec.Code)
	}
	// A global operator may act for any guild.
	if rec := h.postAsset("op", req); rec.Code != http.StatusOK {
		t.Errorf("global operator: %d", rec.Code)
	}

	// Panel list for B shows A's asset with its preview and allow state.
	rec := h.do(http.MethodGet, "/evr/cdn/assets?guild_id="+cdnGuildB, "adminB", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"preview_url":"/evr/cdn/files/`+req.PreviewSHA256) || !strings.Contains(rec.Body.String(), `"allowed":false`) {
		t.Errorf("panel list: %d %s", rec.Code, rec.Body.String())
	}
	if c := h.do(http.MethodGet, "/evr/cdn/assets?guild_id="+cdnGuildB, "adminA", nil).Code; c != http.StatusForbidden {
		t.Errorf("panel list for a guild you don't administer: %d", c)
	}

	if c := h.do(http.MethodDelete, "/evr/cdn/assets/eml-tag", "adminB", nil).Code; c != http.StatusForbidden {
		t.Errorf("delete by another guild: %d", c)
	}
	if c := h.do(http.MethodDelete, "/evr/cdn/assets/eml-tag", "adminA", nil).Code; c != http.StatusNoContent {
		t.Errorf("delete: %d", c)
	}
	if a := h.index("playerA"); len(a.Entries) != 0 {
		t.Errorf("deleted asset still indexed: %+v", a.Entries)
	}
}

func TestAtlasCDN_IndexNeedsTokenAndGuild(t *testing.T) {
	h := newCDNHarness(t)
	if c := h.do(http.MethodGet, "/evr/cdn/index", "", nil).Code; c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := h.do(http.MethodGet, "/evr/cdn/index", "nobody", nil).Code; c != http.StatusNotFound {
		t.Errorf("no active guild: %d", c)
	}
	rec := h.do(http.MethodGet, "/evr/cdn/pubkey", "", nil)
	want := base64.StdEncoding.EncodeToString(h.key.Public().(ed25519.PublicKey))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("pubkey: %d %s", rec.Code, rec.Body.String())
	}
}

// Two guilds' poster arrays share one name: the active guild's own wins, and only one entry per resource is sent.
func TestAtlasCDN_IndexServesEachResourceOnceOwnGuildFirst(t *testing.T) {
	h := newCDNHarness(t)
	// "a-..." sorts before "z-..." so a plain id sort would put guild A's array first in B's index.
	if rec := h.postAsset("adminA", h.poster("adminA", cdnGuildA, "a-posters")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	if rec := h.postAsset("adminB", h.poster("adminB", cdnGuildB, "z-posters")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	b, _ := json.Marshal(cdnAllowRequest{GuildID: cdnGuildB, SourceGuildID: cdnGuildA, Allowed: true})
	if c := h.do(http.MethodPost, "/evr/cdn/allow", "adminB", b).Code; c != http.StatusOK {
		t.Fatal(c)
	}
	idx := h.index("playerB")
	if len(idx.Entries) != 2 {
		t.Fatalf("want 2 entries (one per resource), got %+v", idx.Entries)
	}
	for _, e := range idx.Entries {
		if e.Asset != "z-posters" {
			t.Errorf("B's own array must win, got %s", e.ID)
		}
	}
}

// Global assets reach every guild, ahead of the guild's own asset for the same resource, and only Global Operators
// may upload them.
func TestAtlasCDN_GlobalAssets(t *testing.T) {
	h := newCDNHarness(t)
	card := h.posterNamed("op", atlasCDNGlobal, "update-card", "86300ac728482baf")
	card.Kind = "cosmetic"
	if rec := h.postAsset("adminA", card); rec.Code != http.StatusForbidden {
		t.Errorf("guild admin uploading a global asset: %d", rec.Code)
	}
	if rec := h.postAsset("op", card); rec.Code != http.StatusOK {
		t.Fatalf("global operator: %d %s", rec.Code, rec.Body.String())
	}
	// Guild A tries to replace the update card with its own asset of the same name.
	if rec := h.postAsset("adminA", h.posterNamed("adminA", cdnGuildA, "a-card", "86300ac728482baf")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	for _, player := range []string{"playerA", "playerB"} {
		idx := h.index(player)
		if len(idx.Entries) != 2 {
			t.Fatalf("%s: want the 2 global entries only, got %+v", player, idx.Entries)
		}
		for _, e := range idx.Entries {
			if e.Asset != "update-card" {
				t.Errorf("%s: global art must win, got %s", player, e.ID)
			}
		}
	}
	if c := h.do(http.MethodDelete, "/evr/cdn/assets/update-card", "adminA", nil).Code; c != http.StatusForbidden {
		t.Errorf("guild admin deleting a global asset: %d", c)
	}
}

func TestAtlasCDN_StaticIndexFallback(t *testing.T) {
	h := newCDNHarness(t)
	if c := h.do(http.MethodGet, "/evr/cdn/index.signed.json", "", nil).Code; c != http.StatusNotFound {
		t.Errorf("missing static index: %d", c)
	}
	if err := os.WriteFile(filepath.Join(h.cdn.root, "index.signed.json"), []byte(`{"index":"{}","sigs":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := h.do(http.MethodGet, "/evr/cdn/index.signed.json", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"index":"{}","sigs":[]}` || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("static index: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"))
	}
}

func TestLoadAtlasCDNKey_GeneratesOnceThenReuses(t *testing.T) {
	root := t.TempDir()
	k1, err := loadAtlasCDNKey(nil, root)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := loadAtlasCDNKey(nil, root)
	if err != nil {
		t.Fatal(err)
	}
	if !k1.Equal(k2) {
		t.Error("a second load generated a new key")
	}
	seed := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	k3, err := loadAtlasCDNKey(map[string]string{atlasCDNKeyEnv: seed}, root)
	if err != nil || k3.Equal(k1) {
		t.Errorf("env key not used: %v", err)
	}
	if _, err := loadAtlasCDNKey(map[string]string{atlasCDNKeyEnv: "short"}, root); err == nil {
		t.Error("a bad env key was accepted")
	}
}
