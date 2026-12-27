package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// AtlasCDN serves per-guild content (lobby posters, cosmetics) to EVR-Runtime clients.
//
// An asset belongs to the guild that uploaded it. Another guild sees it only if that guild allows it, per asset or
// for the whole owning guild. A client asks for the index of its ACTIVE guild and gets that guild's own assets plus
// the ones it allows, signed with atlas's Ed25519 key; the client verifies the signature, then fetches each file by
// sha256 and checks the hash.
//
// Routes (all on the API port, Bearer = the Nakama session token EVR-Runtime gets from /evr/runtime/token):
//
//	GET|HEAD /evr/cdn/files/<sha256>                      public, immutable
//	GET      /evr/cdn/index                               Bearer; signed index of the caller's active guild
//	PUT      /evr/cdn/files/<sha256>?size=N&offset=O      Bearer + CDN admin; one chunk (<= atlasCDNChunkMax) of a file
//	POST     /evr/cdn/assets                              Bearer + admin of the asset's guild; create or replace an asset
//	DELETE   /evr/cdn/assets/<asset_id>                   Bearer + admin of the asset's guild
//	GET      /evr/cdn/assets?guild_id=G                   Bearer + admin of G; every asset, with G's allow state (panel)
//	POST     /evr/cdn/allow                               Bearer + admin of guild_id; {"guild_id","source_guild_id","asset_id","allowed"}
//	GET      /evr/cdn/pubkey                              public; {"key":"ATLAS","ed25519":"<base64>"}
//	GET|HEAD /evr/cdn/index.signed.json                   public; <root>/index.signed.json as written by evr-sign
//	                                                      (the client's fallback when /index is 404; dev key)
//
// Files go up in chunks because every custom HTTP route sits behind the API gateway's request size limit
// (socket.max_request_size_bytes, 256 KiB by default, api.go); a 32 MiB DDS cannot go up in one request.
//
// A CDN admin for guild G is a Global Operator, G's owner, a G auditor, or a member holding G's Discord role named
// "Asset Manager" (atlasCDNManagerRole). The asset website (evr_assets_site.go, /evr/assets/) uses the same rule.
const (
	atlasCDNPrefix      = "/evr/cdn/"
	atlasCDNRootEnv     = "EVR_CDN_ROOT"
	atlasCDNKeyEnv      = "EVR_CDN_SIGNING_KEY" // base64 Ed25519 seed (32 bytes); else the key file under the root
	atlasCDNDefaultRoot = "cdn"                 // relative to the server's working directory
	atlasCDNKeyFile     = "atlas-cdn-ed25519.seed"
	atlasCDNMaxFileSize = 256 << 20 // the 4k lobby poster array payload is about 130 MiB
	atlasCDNChunkMax    = 192 << 10
	atlasCDNIndexTTL    = 24 * time.Hour
	atlasCDNSigKey      = "ATLAS"
	atlasCDNCollection  = "AtlasCDN"
	atlasCDNMaxJSON     = 128 << 10
	atlasCDNStaticIndex = "index.signed.json"
	// atlasCDNGlobal as an asset's guild_id makes it global: in every guild's index, ahead of the guild's own
	// assets, whatever the allow lists say. Only Global Operators can upload or delete one (IsAdmin with a non-UUID
	// guild id passes only for them). It is for official art such as the in-menu update card, which a guild must
	// not be able to replace with an asset of the same name.
	atlasCDNGlobal = "global"
	// atlasCDNFallback as an asset's guild_id makes it a default for everyone: in every guild's index, AFTER the
	// guild's own and its allowed guilds' assets, so a guild's asset of the same name replaces it (the default main
	// lobby poster, evr_assets_posterpack.go). Global Operators only, as "global".
	atlasCDNFallback = "fallback"
	// atlasCDNManagerRole is the Discord role (by name, case-insensitive) that lets a member manage a guild's assets.
	atlasCDNManagerRole = "Asset Manager"
)

var (
	atlasCDNSHAPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	atlasCDNSymPattern   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	atlasCDNAssetPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	pngMagic             = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
)

// CDNFile is one file of an asset. Type and Name are 16-hex resource symbols. Platform is "pc", "quest" or ""
// (both): an asset holds a separate descriptor + payload per platform (PC: 256-byte descriptor + DDS; Quest:
// 248-byte descriptor + ASTC 8x8), and the client keeps the entries for its own platform.
type CDNFile struct {
	Platform string `json:"platform"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

// CDNAsset is stored in AtlasCDN as "asset:<id>", owned by the system user.
type CDNAsset struct {
	AssetID       string    `json:"asset_id"`
	GuildID       string    `json:"guild_id"`
	Kind          string    `json:"kind"` // poster | cosmetic
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	PreviewSHA256 string    `json:"preview_sha256"`
	Files         []CDNFile `json:"files"`
	CreatedBy     string    `json:"created_by"`
	UpdatedAt     time.Time `json:"updated_at"`
	// Shared: other guilds may find this asset in the website's catalog and add it to their own index.
	Shared bool `json:"shared,omitempty"`
	// Item: for a cosmetic made on the website, the catalog item it adds (CDN file of type atlasCDNItemType).
	Item *CDNItem `json:"item,omitempty"`
	// ImageSHA256: the uploaded art (PNG) the texture was converted from, shown beside the thumbnail.
	ImageSHA256 string `json:"image_sha256,omitempty"`
	// Conversion: what each platform's texture was encoded as, e.g. {"pc":"b8g8r8a8 512x512","quest":"astcenc 512x512"}.
	Conversion map[string]string `json:"conversion,omitempty"`
	// Grants: per guild, the members that guild's managers gave the item to (their wallet holds cosmetic:<mode>:<item>).
	Grants map[string][]CDNGrant `json:"grants,omitempty"`
}

// CDNItem is a new catalog item: EVR-Runtime copies the stock Template entry and overrides these fields
// (runtime/src/cdn/cdn_catalog.h).
type CDNItem struct {
	Kind         string       `json:"kind"` // decal | pattern | tag | tint | emissive
	InternalName string       `json:"internal_name"`
	Template     string       `json:"template"`
	Rarity       string       `json:"rarity"` // common | fine | superb | epic | legendary | mythic | story
	Colors       [][3]float32 `json:"colors,omitempty"`
	Everyone     bool         `json:"everyone,omitempty"` // every player owns it (evr_assets_everyone.go)
}

// CDNGrant is one member a guild gave an item to.
type CDNGrant struct {
	UserID    string    `json:"user_id"`
	DiscordID string    `json:"discord_id,omitempty"`
	Name      string    `json:"name,omitempty"`
	At        time.Time `json:"at"`
}

// CDNAllow is guild GuildID's allow list, stored as "allow:<guild_id>".
type CDNAllow struct {
	GuildID string   `json:"guild_id"`
	Guilds  []string `json:"guilds"` // every asset of these guilds
	Assets  []string `json:"assets"` // these assets
}

func (a CDNAllow) allows(asset CDNAsset) bool {
	return slices.Contains(a.Guilds, asset.GuildID) || slices.Contains(a.Assets, asset.AssetID)
}

// cdnStore keeps assets, allow lists and the index serial.
type cdnStore interface {
	Assets(ctx context.Context) ([]CDNAsset, error)
	Asset(ctx context.Context, id string) (*CDNAsset, error) // nil, nil when missing
	PutAsset(ctx context.Context, a CDNAsset) error
	DeleteAsset(ctx context.Context, id string) error
	Allow(ctx context.Context, guildID string) (CDNAllow, error)
	PutAllow(ctx context.Context, a CDNAllow) error
	Serial(ctx context.Context) (int64, error)
	BumpSerial(ctx context.Context) error
}

// cdnAuth answers who is calling and what they may do.
type cdnAuth interface {
	User(r *http.Request) (userID string, ok bool)
	IsAdmin(ctx context.Context, userID, guildID string) bool
	ActiveGuild(ctx context.Context, userID string) (string, error)
}

// AtlasCDN is the handler for everything under /evr/cdn/.
type AtlasCDN struct {
	root   string
	key    ed25519.PrivateKey
	store  cdnStore
	auth   cdnAuth
	logger runtime.Logger
	now    func() time.Time
	upload sync.Mutex // serialises chunk appends
}

func NewAtlasCDN(root string, key ed25519.PrivateKey, store cdnStore, auth cdnAuth, logger runtime.Logger) *AtlasCDN {
	return &AtlasCDN{root: root, key: key, store: store, auth: auth, logger: logger, now: time.Now}
}

// PublicKey is the base64 Ed25519 public key clients verify the index with.
func (c *AtlasCDN) PublicKey() string {
	return base64.StdEncoding.EncodeToString(c.key.Public().(ed25519.PublicKey))
}

func (c *AtlasCDN) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, atlasCDNPrefix)
	switch {
	case strings.HasPrefix(rest, "files/"):
		sha := strings.TrimPrefix(rest, "files/")
		if !atlasCDNSHAPattern.MatchString(sha) {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			c.serveFile(w, r, sha)
		case http.MethodPut:
			c.putChunk(w, r, sha)
		default:
			cdnMethodNotAllowed(w, "GET, HEAD, PUT")
		}
	case rest == "index" && r.Method == http.MethodGet:
		c.serveIndex(w, r)
	case rest == atlasCDNStaticIndex && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		c.serveStaticIndex(w, r)
	case rest == "pubkey" && r.Method == http.MethodGet:
		cdnJSON(w, http.StatusOK, map[string]string{"key": atlasCDNSigKey, "ed25519": c.PublicKey()})
	case rest == "assets" && r.Method == http.MethodPost:
		c.postAsset(w, r)
	case rest == "assets" && r.Method == http.MethodGet:
		c.listAssets(w, r)
	case strings.HasPrefix(rest, "assets/") && r.Method == http.MethodDelete:
		c.deleteAsset(w, r, strings.TrimPrefix(rest, "assets/"))
	case rest == "allow" && r.Method == http.MethodPost:
		c.postAllow(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (c *AtlasCDN) filePath(sha string) string { return filepath.Join(c.root, "files", sha) }
func (c *AtlasCDN) partPath(sha string) string { return filepath.Join(c.root, "tmp", sha+".part") }

func (c *AtlasCDN) fileExists(sha string) (int64, bool) {
	info, err := os.Stat(c.filePath(sha))
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	return info.Size(), true
}

// serveStaticIndex serves an index signed offline (evr-sign cdn) from the root, unchanged. Atlas does not read it.
func (c *AtlasCDN) serveStaticIndex(w http.ResponseWriter, r *http.Request) {
	f, err := os.Open(filepath.Join(c.root, atlasCDNStaticIndex))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func (c *AtlasCDN) serveFile(w http.ResponseWriter, r *http.Request, sha string) {
	f, err := os.Open(c.filePath(sha))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	head := make([]byte, len(pngMagic))
	if n, _ := io.ReadFull(f, head); n == len(pngMagic) && slices.Equal(head, pngMagic) {
		w.Header().Set("Content-Type", "image/png") // previews show in <img> as they are
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// putChunk appends one chunk at ?offset to the partial upload of sha (declared total ?size). When the part reaches
// size it is hashed; a match moves it into files/, a mismatch discards it. Reply: {"received","complete"}.
// A file that already exists is complete at once, so a client can skip what the CDN has.
func (c *AtlasCDN) putChunk(w http.ResponseWriter, r *http.Request, sha string) {
	userID, ok := c.auth.User(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	if !c.isAnyAdmin(r.Context(), userID, r.URL.Query().Get("guild_id")) {
		cdnError(w, http.StatusForbidden, "not a CDN admin of guild_id")
		return
	}
	size, err1 := strconv.ParseInt(r.URL.Query().Get("size"), 10, 64)
	offset, err2 := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err1 != nil || err2 != nil || size <= 0 || size > atlasCDNMaxFileSize || offset < 0 || offset >= size {
		cdnError(w, http.StatusBadRequest, fmt.Sprintf("size must be 1..%d and 0 <= offset < size", atlasCDNMaxFileSize))
		return
	}
	c.appendChunk(w, r, userID, sha, size, offset)
}

// appendChunk is the shared body of a chunk upload (the CDN's PUT and the asset website's upload).
func (c *AtlasCDN) appendChunk(w http.ResponseWriter, r *http.Request, userID, sha string, size, offset int64) {
	if n, ok := c.fileExists(sha); ok {
		cdnJSON(w, http.StatusOK, map[string]any{"received": n, "complete": true})
		return
	}
	chunk, err := io.ReadAll(io.LimitReader(r.Body, atlasCDNChunkMax+1))
	if err != nil {
		cdnError(w, http.StatusBadRequest, "could not read the chunk (chunks are at most 192 KiB)")
		return
	}
	if len(chunk) == 0 || len(chunk) > atlasCDNChunkMax || offset+int64(len(chunk)) > size {
		cdnError(w, http.StatusBadRequest, fmt.Sprintf("chunk must be 1..%d bytes and end within size", atlasCDNChunkMax))
		return
	}

	c.upload.Lock()
	defer c.upload.Unlock()
	if err := os.MkdirAll(filepath.Join(c.root, "tmp"), 0o755); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	part := c.partPath(sha)
	have := int64(0)
	if info, err := os.Stat(part); err == nil {
		have = info.Size()
	}
	if offset != have {
		// Tell the client where to resume.
		cdnJSON(w, http.StatusConflict, map[string]any{"received": have, "complete": false, "error": "offset must equal received"})
		return
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	_, werr := f.Write(chunk)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		cdnError(w, http.StatusInternalServerError, "write failed")
		return
	}
	have += int64(len(chunk))
	if have < size {
		cdnJSON(w, http.StatusOK, map[string]any{"received": have, "complete": false})
		return
	}
	sum, err := sha256File(part)
	if err != nil || sum != sha {
		_ = os.Remove(part)
		cdnError(w, http.StatusUnprocessableEntity, "sha256 of the uploaded bytes does not match; upload discarded")
		return
	}
	if err := os.MkdirAll(filepath.Join(c.root, "files"), 0o755); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	if err := os.Rename(part, c.filePath(sha)); err != nil {
		cdnError(w, http.StatusInternalServerError, "could not store the file")
		return
	}
	c.logger.WithFields(map[string]any{"uid": userID, "sha256": sha, "size": size}).Info("AtlasCDN file stored")
	cdnJSON(w, http.StatusOK, map[string]any{"received": have, "complete": true})
}

// storeBytes writes b content-addressed (files/<sha256>) and returns its sha256; an existing file is kept.
func (c *AtlasCDN) storeBytes(b []byte) (string, error) {
	sum := sha256.Sum256(b)
	sha := hex.EncodeToString(sum[:])
	if _, ok := c.fileExists(sha); ok {
		return sha, nil
	}
	if err := os.MkdirAll(filepath.Join(c.root, "files"), 0o755); err != nil {
		return "", err
	}
	tmp := c.filePath(sha) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, c.filePath(sha)); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return sha, nil
}

// readFile returns a stored file (at most max bytes).
func (c *AtlasCDN) readFile(sha string, max int64) ([]byte, error) {
	if !atlasCDNSHAPattern.MatchString(sha) {
		return nil, errors.New("not a sha256")
	}
	n, ok := c.fileExists(sha)
	if !ok {
		return nil, errors.New("has not been uploaded")
	}
	if n > max {
		return nil, fmt.Errorf("is larger than %d bytes", max)
	}
	return os.ReadFile(c.filePath(sha))
}

// isAnyAdmin: a chunk is not yet tied to an asset, so the uploader names the guild it uploads for.
func (c *AtlasCDN) isAnyAdmin(ctx context.Context, userID, guildID string) bool {
	if guildID == "" {
		guildID = uuid.Nil.String()
	}
	return c.auth.IsAdmin(ctx, userID, guildID)
}

type cdnAssetRequest struct {
	AssetID       string    `json:"asset_id"`
	GuildID       string    `json:"guild_id"`
	Kind          string    `json:"kind"`
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	PreviewSHA256 string    `json:"preview_sha256"`
	Files         []CDNFile `json:"files"`
}

func (c *AtlasCDN) postAsset(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.auth.User(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	var req cdnAssetRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, atlasCDNMaxJSON)).Decode(&req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := c.validateAsset(&req); err != nil {
		cdnError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !c.auth.IsAdmin(r.Context(), userID, req.GuildID) {
		cdnError(w, http.StatusForbidden, "not a CDN admin of guild_id")
		return
	}
	existing, err := c.store.Asset(r.Context(), req.AssetID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	if existing != nil && existing.GuildID != req.GuildID {
		cdnError(w, http.StatusConflict, "asset_id belongs to another guild")
		return
	}
	asset := CDNAsset{
		AssetID: req.AssetID, GuildID: req.GuildID, Kind: req.Kind, Title: req.Title, Description: req.Description,
		PreviewSHA256: req.PreviewSHA256, Files: req.Files, CreatedBy: userID, UpdatedAt: c.now().UTC(),
	}
	if err := c.store.PutAsset(r.Context(), asset); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	c.bump(r.Context())
	c.logger.WithFields(map[string]any{"uid": userID, "asset_id": asset.AssetID, "guild_id": asset.GuildID, "files": len(asset.Files)}).Info("AtlasCDN asset saved")
	cdnJSON(w, http.StatusOK, asset)
}

func (c *AtlasCDN) validateAsset(req *cdnAssetRequest) error {
	req.Title = strings.TrimSpace(req.Title)
	req.Description = strings.TrimSpace(req.Description)
	switch {
	case !atlasCDNAssetPattern.MatchString(req.AssetID):
		return errors.New("asset_id must be 1-64 of a-z 0-9 _ . - starting with a letter or digit")
	case req.GuildID != atlasCDNGlobal && req.GuildID != atlasCDNFallback && uuid.FromStringOrNil(req.GuildID).IsNil():
		return errors.New(`guild_id must be a guild group id, or "global" / "fallback" (Global Operators only)`)
	case req.Kind != "poster" && req.Kind != "cosmetic":
		return errors.New("kind must be poster or cosmetic")
	case req.Title == "" || len(req.Title) > 128:
		return errors.New("title must be 1-128 bytes")
	case len(req.Description) > 2048:
		return errors.New("description must be at most 2048 bytes")
	case len(req.Files) == 0 || len(req.Files) > 64:
		return errors.New("files must hold 1-64 entries")
	}
	if !atlasCDNSHAPattern.MatchString(req.PreviewSHA256) {
		return errors.New("preview_sha256 must be 64 lowercase hex; upload the preview PNG first")
	}
	if err := c.checkPNG(req.PreviewSHA256); err != nil {
		return err
	}
	for i := range req.Files {
		f := &req.Files[i]
		if f.Platform != "" && f.Platform != "pc" && f.Platform != "quest" {
			return fmt.Errorf("files[%d]: platform must be pc, quest or empty (both)", i)
		}
		if !atlasCDNSymPattern.MatchString(f.Type) || !atlasCDNSymPattern.MatchString(f.Name) {
			return fmt.Errorf("files[%d]: type and name must be 16 lowercase hex", i)
		}
		if !atlasCDNSHAPattern.MatchString(f.SHA256) {
			return fmt.Errorf("files[%d]: sha256 must be 64 lowercase hex", i)
		}
		n, ok := c.fileExists(f.SHA256)
		if !ok {
			return fmt.Errorf("files[%d]: %s has not been uploaded", i, f.SHA256)
		}
		f.Size = n // the stored size, whatever the request said
	}
	return nil
}

func (c *AtlasCDN) checkPNG(sha string) error {
	f, err := os.Open(c.filePath(sha))
	if err != nil {
		return errors.New("preview_sha256 has not been uploaded")
	}
	defer f.Close()
	head := make([]byte, len(pngMagic))
	if _, err := io.ReadFull(f, head); err != nil || !slices.Equal(head, pngMagic) {
		return errors.New("the preview is not a PNG")
	}
	return nil
}

func (c *AtlasCDN) deleteAsset(w http.ResponseWriter, r *http.Request, id string) {
	userID, ok := c.auth.User(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	asset, err := c.store.Asset(r.Context(), id)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	if asset == nil {
		http.NotFound(w, r)
		return
	}
	if !c.auth.IsAdmin(r.Context(), userID, asset.GuildID) {
		cdnError(w, http.StatusForbidden, "not a CDN admin of the asset's guild")
		return
	}
	// The files stay: they are content-addressed and may be shared with another asset.
	if err := c.store.DeleteAsset(r.Context(), id); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	c.bump(r.Context())
	c.logger.WithFields(map[string]any{"uid": userID, "asset_id": id}).Info("AtlasCDN asset deleted")
	w.WriteHeader(http.StatusNoContent)
}

// cdnPanelAsset is one row of the panel list: the asset, its preview URL and whether guild_id shows it.
type cdnPanelAsset struct {
	CDNAsset
	PreviewURL string `json:"preview_url"`
	Own        bool   `json:"own"`
	Allowed    bool   `json:"allowed"`       // shown to guild_id's players (own assets always are)
	ViaGuild   bool   `json:"allowed_guild"` // allowed through a whole-guild allow
}

func (c *AtlasCDN) listAssets(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.auth.User(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	guildID := r.URL.Query().Get("guild_id")
	if uuid.FromStringOrNil(guildID).IsNil() || !c.auth.IsAdmin(r.Context(), userID, guildID) {
		cdnError(w, http.StatusForbidden, "not a CDN admin of guild_id")
		return
	}
	assets, err := c.store.Assets(r.Context())
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	allow, err := c.store.Allow(r.Context(), guildID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	out := make([]cdnPanelAsset, 0, len(assets))
	for _, a := range assets {
		own := a.GuildID == guildID
		global := a.GuildID == atlasCDNGlobal
		out = append(out, cdnPanelAsset{
			CDNAsset: a, PreviewURL: atlasCDNPrefix + "files/" + a.PreviewSHA256, Own: own,
			Allowed: own || global || allow.allows(a), ViaGuild: slices.Contains(allow.Guilds, a.GuildID),
		})
	}
	cdnJSON(w, http.StatusOK, map[string]any{"guild_id": guildID, "allow": allow, "assets": out})
}

type cdnAllowRequest struct {
	GuildID       string `json:"guild_id"`        // the guild whose allow list changes
	SourceGuildID string `json:"source_guild_id"` // the guild that owns the assets
	AssetID       string `json:"asset_id"`        // empty: every asset of source_guild_id
	Allowed       bool   `json:"allowed"`
}

func (c *AtlasCDN) postAllow(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.auth.User(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	var req cdnAllowRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, atlasCDNMaxJSON)).Decode(&req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if uuid.FromStringOrNil(req.GuildID).IsNil() {
		cdnError(w, http.StatusBadRequest, "guild_id must be a guild group id")
		return
	}
	if req.AssetID == "" && (uuid.FromStringOrNil(req.SourceGuildID).IsNil() || req.SourceGuildID == req.GuildID) {
		cdnError(w, http.StatusBadRequest, "source_guild_id must be another guild's id, or give asset_id")
		return
	}
	if req.AssetID != "" && !atlasCDNAssetPattern.MatchString(req.AssetID) {
		cdnError(w, http.StatusBadRequest, "invalid asset_id")
		return
	}
	if !c.auth.IsAdmin(r.Context(), userID, req.GuildID) {
		cdnError(w, http.StatusForbidden, "not a CDN admin of guild_id")
		return
	}
	allow, err := c.store.Allow(r.Context(), req.GuildID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	allow.GuildID = req.GuildID
	if req.AssetID != "" {
		allow.Assets = setMember(allow.Assets, req.AssetID, req.Allowed)
	} else {
		allow.Guilds = setMember(allow.Guilds, req.SourceGuildID, req.Allowed)
	}
	if err := c.store.PutAllow(r.Context(), allow); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	c.bump(r.Context())
	c.logger.WithFields(map[string]any{"uid": userID, "guild_id": req.GuildID, "source_guild_id": req.SourceGuildID, "asset_id": req.AssetID, "allowed": req.Allowed}).Info("AtlasCDN allow changed")
	cdnJSON(w, http.StatusOK, allow)
}

func setMember(list []string, v string, present bool) []string {
	i := slices.Index(list, v)
	switch {
	case present && i < 0:
		list = append(list, v)
	case !present && i >= 0:
		list = slices.Delete(list, i, i+1)
	}
	slices.Sort(list)
	if list == nil {
		list = []string{}
	}
	return list
}

// bump raises the serial so clients see a change. A failure is logged, not returned: the change itself is saved,
// and the next change bumps again.
func (c *AtlasCDN) bump(ctx context.Context) {
	if err := c.store.BumpSerial(ctx); err != nil {
		c.logger.WithField("error", err).Warn("AtlasCDN serial not bumped; clients see this change after the next one")
	}
}

type cdnIndexEntry struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Platform string `json:"platform"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Asset    string `json:"asset"`
	Title    string `json:"title"`
}

type cdnIndex struct {
	Schema  int             `json:"schema"`
	Serial  int64           `json:"serial"`
	Expires int64           `json:"expires"`
	GuildID string          `json:"guild_id"`
	Entries []cdnIndexEntry `json:"entries"`
}

type cdnSig struct {
	Key string `json:"key"`
	Sig string `json:"sig"`
}

// cdnIndexRank orders the index: global assets, then the guild's own, then allowed guilds' assets.
func cdnIndexRank(a CDNAsset, guildID string) int {
	switch a.GuildID {
	case atlasCDNGlobal:
		return 0
	case guildID:
		return 1
	case atlasCDNFallback:
		return 3
	}
	return 2
}

// cdnIndexEntries is guildID's view: global assets, its own assets, then the ones its allow list admits, each group
// in asset id order. One resource is served once: the first entry for a (platform, type, name) wins, so global art
// cannot be replaced by a guild, the guild's own asset beats an allowed guild's (two guilds' poster arrays share one
// name), and among allowed guilds the lower asset id wins. The client also keeps the first entry per resource, so the order is part of the contract.
func cdnIndexEntries(guildID string, assets []CDNAsset, allow CDNAllow) []cdnIndexEntry {
	slices.SortFunc(assets, func(a, b CDNAsset) int {
		if ra, rb := cdnIndexRank(a, guildID), cdnIndexRank(b, guildID); ra != rb {
			return ra - rb
		}
		return strings.Compare(a.AssetID, b.AssetID)
	})
	type resource struct{ platform, typ, name string }
	served := map[resource]bool{}
	entries := []cdnIndexEntry{}
	for _, a := range assets {
		if a.GuildID != guildID && a.GuildID != atlasCDNGlobal && a.GuildID != atlasCDNFallback && !allow.allows(a) {
			continue
		}
		for n, f := range a.Files {
			key := resource{f.Platform, f.Type, f.Name}
			if served[key] {
				continue
			}
			served[key] = true
			entries = append(entries, cdnIndexEntry{
				ID: fmt.Sprintf("%s/%d", a.AssetID, n), Kind: a.Kind, Platform: f.Platform, Type: f.Type, Name: f.Name,
				SHA256: f.SHA256, Size: f.Size, Asset: a.AssetID, Title: a.Title,
			})
		}
	}
	return entries
}

func (c *AtlasCDN) serveIndex(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.auth.User(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	ctx := r.Context()
	guildID, err := c.auth.ActiveGuild(ctx, userID)
	if err != nil || uuid.FromStringOrNil(guildID).IsNil() {
		cdnError(w, http.StatusNotFound, "no active guild")
		return
	}
	env, err := c.signedIndex(ctx, guildID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	cdnJSON(w, http.StatusOK, env)
}

// cdnEnvelope is the signed index as clients get it.
type cdnEnvelope struct {
	Index string   `json:"index"`
	Sigs  []cdnSig `json:"sigs"`
}

// signedIndex builds and signs guildID's index (what a player whose active guild is guildID gets).
func (c *AtlasCDN) signedIndex(ctx context.Context, guildID string) (cdnEnvelope, error) {
	assets, err := c.store.Assets(ctx)
	if err != nil {
		return cdnEnvelope{}, err
	}
	allow, err := c.store.Allow(ctx, guildID)
	if err != nil {
		return cdnEnvelope{}, err
	}
	serial, err := c.store.Serial(ctx)
	if err != nil {
		return cdnEnvelope{}, err
	}
	index, err := json.Marshal(cdnIndex{
		Schema: 1, Serial: serial, Expires: c.now().Add(atlasCDNIndexTTL).Unix(), GuildID: guildID,
		Entries: cdnIndexEntries(guildID, assets, allow),
	})
	if err != nil {
		return cdnEnvelope{}, err
	}
	sig := ed25519.Sign(c.key, index)
	return cdnEnvelope{Index: string(index), Sigs: []cdnSig{{Key: atlasCDNSigKey, Sig: base64.StdEncoding.EncodeToString(sig)}}}, nil
}

func cdnJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func cdnError(w http.ResponseWriter, status int, msg string) {
	cdnJSON(w, status, map[string]string{"error": msg})
}

func cdnMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	cdnError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// loadAtlasCDNKey reads the signing key from EVR_CDN_SIGNING_KEY (base64 seed), else from <root>/atlas-cdn-ed25519.seed,
// generating that file once. Keep the file: a new key means every client needs the new public key.
func loadAtlasCDNKey(vars map[string]string, root string) (ed25519.PrivateKey, error) {
	if s := vars[atlasCDNKeyEnv]; s != "" {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s must be a base64 %d-byte Ed25519 seed", atlasCDNKeyEnv, ed25519.SeedSize)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	path := filepath.Join(root, atlasCDNKeyFile)
	if b, err := os.ReadFile(path); err == nil {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s is not a base64 %d-byte Ed25519 seed", path, ed25519.SeedSize)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(seed)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// ---- Nakama-backed store and auth ----

type nkCDNStore struct{ nk runtime.NakamaModule }

func (s nkCDNStore) read(ctx context.Context, key string, dst any) (string, bool, error) {
	objs, err := s.nk.StorageRead(ctx, []*runtime.StorageRead{{Collection: atlasCDNCollection, Key: key, UserID: SystemUserID}})
	if err != nil {
		return "", false, err
	}
	if len(objs) == 0 {
		return "", false, nil
	}
	if err := json.Unmarshal([]byte(objs[0].Value), dst); err != nil {
		return "", false, err
	}
	return objs[0].Version, true, nil
}

func (s nkCDNStore) write(ctx context.Context, key string, v any, version string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection: atlasCDNCollection, Key: key, UserID: SystemUserID, Value: string(b), Version: version,
		PermissionRead: runtime.STORAGE_PERMISSION_NO_READ, PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE,
	}})
	return err
}

func (s nkCDNStore) Assets(ctx context.Context) ([]CDNAsset, error) {
	var out []CDNAsset
	cursor := ""
	for {
		objs, next, err := s.nk.StorageList(ctx, "", SystemUserID, atlasCDNCollection, 100, cursor)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if !strings.HasPrefix(o.Key, "asset:") {
				continue
			}
			var a CDNAsset
			if json.Unmarshal([]byte(o.Value), &a) == nil {
				out = append(out, a)
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

func (s nkCDNStore) Asset(ctx context.Context, id string) (*CDNAsset, error) {
	var a CDNAsset
	_, ok, err := s.read(ctx, "asset:"+id, &a)
	if err != nil || !ok {
		return nil, err
	}
	return &a, nil
}

func (s nkCDNStore) PutAsset(ctx context.Context, a CDNAsset) error {
	return s.write(ctx, "asset:"+a.AssetID, a, "")
}

func (s nkCDNStore) DeleteAsset(ctx context.Context, id string) error {
	return s.nk.StorageDelete(ctx, []*runtime.StorageDelete{{Collection: atlasCDNCollection, Key: "asset:" + id, UserID: SystemUserID}})
}

func (s nkCDNStore) Allow(ctx context.Context, guildID string) (CDNAllow, error) {
	a := CDNAllow{GuildID: guildID, Guilds: []string{}, Assets: []string{}}
	_, _, err := s.read(ctx, "allow:"+guildID, &a)
	return a, err
}

func (s nkCDNStore) PutAllow(ctx context.Context, a CDNAllow) error {
	return s.write(ctx, "allow:"+a.GuildID, a, "")
}

type cdnSerial struct {
	Serial int64 `json:"serial"`
}

func (s nkCDNStore) Serial(ctx context.Context) (int64, error) {
	var v cdnSerial
	_, _, err := s.read(ctx, "serial", &v)
	return v.Serial, err
}

// BumpSerial increments the serial under the storage version, retrying a concurrent bump.
func (s nkCDNStore) BumpSerial(ctx context.Context) error {
	var err error
	for range 5 {
		var v cdnSerial
		version, ok, rerr := s.read(ctx, "serial", &v)
		if rerr != nil {
			return rerr
		}
		if !ok {
			version = "*" // create only
		}
		v.Serial++
		if err = s.write(ctx, "serial", v, version); err == nil {
			return nil
		}
	}
	return err
}

type nkCDNAuth struct {
	nk         runtime.NakamaModule
	db         *sql.DB
	signingKey []byte
	roles      *discordRoleChecker // nil: no Discord (tests); the Asset Manager rule is then off
}

func (a nkCDNAuth) User(r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return "", false
	}
	userID, _, _, exp, _, _, ok := parseToken(a.signingKey, strings.TrimPrefix(auth, prefix))
	if !ok || exp < time.Now().Unix() {
		return "", false
	}
	return userID.String(), true
}

func (a nkCDNAuth) IsAdmin(ctx context.Context, userID, guildID string) bool {
	if ok, err := CheckSystemGroupMembership(ctx, a.db, userID, GroupGlobalOperators); err == nil && ok {
		return true
	}
	if uuid.FromStringOrNil(guildID).IsNil() {
		return false
	}
	gg, err := GuildGroupLoad(ctx, a.nk, guildID)
	if err != nil || gg == nil {
		return false
	}
	if gg.IsOwner(userID) || gg.IsAuditor(userID) {
		return true
	}
	if a.roles == nil {
		return false
	}
	discordID, err := GetDiscordIDByUserID(ctx, a.db, userID)
	if err != nil || discordID == "" {
		return false
	}
	return a.roles.HasRole(gg.GuildID, discordID, atlasCDNManagerRole)
}

func (a nkCDNAuth) ActiveGuild(ctx context.Context, userID string) (string, error) {
	p, err := EVRProfileLoad(ctx, a.nk, userID)
	if err != nil {
		return "", err
	}
	return p.GetActiveGroupID().String(), nil
}

// RegisterAtlasCDN registers /evr/cdn/. Root: runtime env EVR_CDN_ROOT, or "cdn" in the working directory.
func RegisterAtlasCDN(logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, vars map[string]string, initializer runtime.Initializer, dg *discordgo.Session) error {
	root := vars[atlasCDNRootEnv]
	if root == "" {
		root = atlasCDNDefaultRoot
	}
	key, err := loadAtlasCDNKey(vars, root)
	if err != nil {
		return fmt.Errorf("AtlasCDN signing key: %w", err)
	}
	gonk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok {
		return errors.New("AtlasCDN needs the Go runtime module")
	}
	var roles *discordRoleChecker
	if dg != nil {
		roles = newDiscordRoleChecker(dg)
	}
	auth := nkCDNAuth{nk: nk, db: db, signingKey: []byte(gonk.config.GetSession().EncryptionKey), roles: roles}
	cdn := NewAtlasCDN(root, key, nkCDNStore{nk: nk}, auth, logger)
	logger.WithFields(map[string]any{"root": root, "ed25519": cdn.PublicKey()}).Info("AtlasCDN serving " + atlasCDNPrefix)
	if err := initializer.RegisterHttp(atlasCDNPrefix+"{rest:.*}", cdn.ServeHTTP,
		http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete); err != nil {
		return err
	}
	// The guild asset website (/evr/assets/): Discord sign-in, uploads, conversion, sharing, grants.
	return RegisterAssetSite(logger, db, nk, vars, initializer, cdn, roles, dg)
}
