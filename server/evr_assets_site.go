package server

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// The guild asset website, served by atlas at /evr/assets/ on the API port, on top of AtlasCDN (evr_atlascdn.go).
//
// Sign-in is Discord OAuth2 (scope identify) through the atlas bot's application: runtime env DISCORD_CLIENT_ID
// (default: the bot's own id), DISCORD_CLIENT_SECRET and EVR_ASSETS_REDIRECT_URI (default
// <EVR_ASSETS_PUBLIC_URL>/evr/assets/auth/callback). The signed-in Discord account must have an atlas account.
// A user manages every guild where they are a Global Operator, the owner, an auditor or hold the Discord role
// "Asset Manager" (the same rule as the CDN's admin routes). For those guilds they can:
//   - add cosmetics: decal, pattern, tag (art PNG + thumbnail PNG), tint (2 colours), emissive (1-8 colours);
//     the PNGs are converted to PC (DDS B8G8R8A8 + 256-byte descriptor) and Quest (ASTC 8x8 + 248-byte descriptor)
//     textures, the catalog item becomes a spec EVR-Runtime appends to the game's item list (cdn_catalog.h);
//   - set the guild's lobby poster (the texture evr_lobby_poster, 2048 x 1024);
//   - share an asset with every guild, add another guild's shared asset, delete their own;
//   - choose which guild members own a cosmetic (wallet cosmetic:arena:<item> and cosmetic:combat:<item>);
//   - see the guild's signed index exactly as EVR-Runtime gets it.
//
// The session is an HMAC-signed cookie (key: EVR_ASSETS_SESSION_KEY, else derived from the session encryption key).
// State-changing API calls need the header X-EVR-Assets: 1 (a cross-site form cannot send it). Uploads go up in 192 KiB
// chunks, like the CDN's own, because every custom route sits behind the API's request size limit.
//
// Dev only: EVR_ASSETS_DEV_LOGIN=1 enables GET /evr/assets/auth/dev?discord_id=N from a loopback address, to sign in
// without Discord OAuth on a local test stack. Never set it on a public server.

const (
	assetSitePrefix     = "/evr/assets/"
	assetSiteCookie     = "evr_assets"
	assetSiteState      = "evr_assets_state"
	assetSiteSessionTTL = 12 * time.Hour
	assetSiteCSRFHeader = "X-EVR-Assets"
	assetLobbyPoster    = "evr_lobby_poster" // the texture Atlas names in the lobby poster config for EVR-Runtime
	assetPosterW        = 2048
	assetPosterH        = 1024
	assetThumbSide      = 128
	assetMaxArtSide     = 1024
)

//go:embed evr_assets_web
var assetSiteWeb embed.FS

// atlasCDNItemType is the CDN resource type of a catalog item spec (EVR-Runtime: Symbol64("evr_cdn_cosmetic")).
var atlasCDNItemType = fmt.Sprintf("%016x", uint64(evr.ToSymbol("evr_cdn_cosmetic")))

// assetKinds: the cosmetic kinds the website makes, each a copy of a stock catalog entry of the same kind.
var assetKinds = map[string]struct {
	Template string
	Prefix   string
	Art      bool   // needs an art PNG (else colours)
	Colors   [2]int // allowed colour count range
	Fit      texFit
	Label    string
	ArtHint  string // what the art becomes in game
}{
	"decal":   {Template: "rwd_decal_ramen_a", Prefix: "rwd_decal", Art: true, Fit: texFit{Max: assetMaxArtSide}, Label: "Decal", ArtHint: "square, up to 1024 px (stock: 512 × 512)"},
	"pattern": {Template: "rwd_pattern_s1_a", Prefix: "rwd_pattern", Art: true, Fit: texFit{Max: assetMaxArtSide}, Label: "Pattern", ArtHint: "square, up to 1024 px (stock: 1024 × 1024)"},
	"tag":     {Template: "rwd_tag_0027", Prefix: "rwd_tag", Art: true, Fit: texFit{Max: assetMaxArtSide}, Label: "Tag", ArtHint: "wide, 4:1 (stock: 2048 × 512)"},
	// Banners, medals and PIPs are one picture each, like decals (stock sizes from the game's textures).
	"banner":   {Template: "rwd_banner_s1_basic", Prefix: "rwd_banner", Art: true, Fit: texFit{W: 1024, H: 2048, Cover: true}, Label: "Banner", ArtHint: "tall, 1:2, cropped to 1024 × 2048 (stock: 2048 × 4096)"},
	"medal":    {Template: "rwd_medal_s1_arena_bronze", Prefix: "rwd_medal", Art: true, Fit: texFit{W: 512, H: 512, Cover: true}, Label: "Medal", ArtHint: "square, cropped to 512 × 512"},
	"pip":      {Template: "rwd_pip_0001", Prefix: "rwd_pip", Art: true, Fit: texFit{W: 1024, H: 512, Cover: true}, Label: "PIP", ArtHint: "wide, 2:1, cropped to 1024 × 512"},
	"tint":     {Template: "tint_neutral_a_default", Prefix: "rwd_tint", Colors: [2]int{2, 2}, Label: "Tint"},
	"emissive": {Template: "rwd_emissive_0014", Prefix: "rwd_emissive", Colors: [2]int{1, 8}, Label: "Emissive"},
}

// assetRarities: the game's rarity symbols are the hash of the lowercase name (checked against the stock list).
// "story" is not the game's: EVR-Runtime draws it (pink frame, "Story" label; runtime src/cosmetics).
var assetRarities = []string{"common", "fine", "superb", "epic", "legendary", "mythic", "story"}

var assetSlugPattern = regexp.MustCompile(`[^a-z0-9]+`)

// ---- who the user is and which guilds they manage ----

type siteGuild struct {
	GroupID string `json:"group_id"`
	GuildID string `json:"guild_id"`
	Name    string `json:"name"`
	IconURL string `json:"icon_url,omitempty"`
	Why     string `json:"why"` // asset_manager | owner | auditor | global_operator
}

type siteMember struct {
	UserID    string `json:"user_id,omitempty"` // empty: no atlas account yet (cannot own items)
	DiscordID string `json:"discord_id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

type siteUser struct {
	UserID    string `json:"u"`
	DiscordID string `json:"d"`
	Name      string `json:"n"`
	Avatar    string `json:"a,omitempty"`
	Expires   int64  `json:"e"`
}

// assetDirectory answers the Discord and account questions (nk + Discord in atlas, a fake in tests).
type assetDirectory interface {
	UserByDiscordID(ctx context.Context, discordID string) (string, error)
	ManagedGuilds(ctx context.Context, userID, discordID string) ([]siteGuild, error)
	GuildName(ctx context.Context, groupID string) string
	SearchMembers(ctx context.Context, groupID, query string) ([]siteMember, error)
	IsMember(ctx context.Context, groupID, userID string) bool
	SetOwned(ctx context.Context, userID, item string, owned bool) error // also pushes the profile to the player in game
	RefreshAllProfiles()                                                 // every player in game gets their profile again
	StockGrants(ctx context.Context, groupID string) (map[string][]CDNGrant, error)
	PutStockGrants(ctx context.Context, groupID string, grants map[string][]CDNGrant) error
}

// discordOAuth exchanges a code for the signed-in Discord user.
type discordOAuth interface {
	AuthURL(state string) string
	User(ctx context.Context, code string) (siteMember, error)
	Configured() bool
}

// AssetSite is the handler for /evr/assets/.
type AssetSite struct {
	cdn         *AtlasCDN
	dir         assetDirectory
	oauth       discordOAuth
	key         []byte
	devLogin    bool
	astcenc     string
	logger      runtime.Logger
	now         func() time.Time
	stock       *stockCatalog // the game's stock catalogue; nil when not exported
	catalogDir  string        // the cosmetics catalogue's folder (evr_cosmetic_catalog.go)
	posterPacks []posterPack  // the poster pack zips (evr_assets_posterpack.go); nil: none
	mu          sync.Mutex    // serialises asset edits (read-modify-write of one asset)
}

func NewAssetSite(cdn *AtlasCDN, dir assetDirectory, oauth discordOAuth, key []byte, devLogin bool, astcenc string, logger runtime.Logger) *AssetSite {
	return &AssetSite{cdn: cdn, dir: dir, oauth: oauth, key: key, devLogin: devLogin, astcenc: astcenc, logger: logger, now: time.Now}
}

func (s *AssetSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, assetSitePrefix)
	if r.URL.Path == strings.TrimSuffix(assetSitePrefix, "/") {
		http.Redirect(w, r, assetSitePrefix, http.StatusFound)
		return
	}
	switch {
	case rest == "auth/login":
		s.login(w, r)
	case rest == "auth/callback":
		s.callback(w, r)
	case rest == "auth/dev":
		s.dev(w, r)
	case rest == "auth/logout" && r.Method == http.MethodPost:
		s.logout(w, r)
	case strings.HasPrefix(rest, "stock/icons/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.stockIcon(w, r, strings.TrimPrefix(rest, "stock/icons/"))
	case strings.HasPrefix(rest, "api/"):
		s.api(w, r, strings.TrimPrefix(rest, "api/"))
	default:
		s.static(w, r, rest)
	}
}

func (s *AssetSite) static(w http.ResponseWriter, r *http.Request, rest string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		cdnMethodNotAllowed(w, "GET, HEAD")
		return
	}
	name := rest
	if name == "" {
		name = "index.html"
	}
	b, err := fs.ReadFile(assetSiteWeb, "evr_assets_web/"+name)
	if err != nil || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	switch {
	case strings.HasSuffix(name, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case strings.HasSuffix(name, ".js"):
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case strings.HasSuffix(name, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(name, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob: https://cdn.discordapp.com; style-src 'self' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; script-src 'self'; connect-src 'self'; frame-ancestors 'none'")
	_, _ = w.Write(b)
}

// ---- session ----

func (s *AssetSite) sign(payload []byte) string {
	m := hmac.New(sha256.New, s.key)
	m.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *AssetSite) verify(v string) ([]byte, bool) {
	p, sig, ok := strings.Cut(v, ".")
	if !ok {
		return nil, false
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(p)
	mac, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	m := hmac.New(sha256.New, s.key)
	m.Write(payload)
	return payload, hmac.Equal(mac, m.Sum(nil))
}

func (s *AssetSite) user(r *http.Request) (*siteUser, bool) {
	c, err := r.Cookie(assetSiteCookie)
	if err != nil {
		return nil, false
	}
	payload, ok := s.verify(c.Value)
	if !ok {
		return nil, false
	}
	var u siteUser
	if json.Unmarshal(payload, &u) != nil || u.Expires < s.now().Unix() || u.UserID == "" {
		return nil, false
	}
	return &u, true
}

// proxiedRequest: the request came through a proxy or tunnel (Cloudflare Tunnel connects from 127.0.0.1, so loopback
// alone does not mean "this machine"). cloudflared always adds Cf-Connecting-IP and X-Forwarded-For.
func proxiedRequest(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Real-Ip", "Forwarded", "Cf-Connecting-Ip", "Cf-Ray", "Cdn-Loop"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *AssetSite) setSession(w http.ResponseWriter, r *http.Request, u siteUser) {
	u.Expires = s.now().Add(assetSiteSessionTTL).Unix()
	b, _ := json.Marshal(u)
	http.SetCookie(w, &http.Cookie{Name: assetSiteCookie, Value: s.sign(b), Path: assetSitePrefix, HttpOnly: true,
		Secure: secureRequest(r), SameSite: http.SameSiteLaxMode, MaxAge: int(assetSiteSessionTTL.Seconds())})
}

func (s *AssetSite) login(w http.ResponseWriter, r *http.Request) {
	if !s.oauth.Configured() {
		http.Redirect(w, r, assetSitePrefix+"?error=oauth_not_configured", http.StatusFound)
		return
	}
	state := make([]byte, 18)
	_, _ = rand.Read(state)
	st := base64.RawURLEncoding.EncodeToString(state)
	http.SetCookie(w, &http.Cookie{Name: assetSiteState, Value: st, Path: assetSitePrefix, HttpOnly: true,
		Secure: secureRequest(r), SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, s.oauth.AuthURL(st), http.StatusFound)
}

func (s *AssetSite) callback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(assetSiteState)
	q := r.URL.Query()
	if err != nil || c.Value == "" || !hmac.Equal([]byte(c.Value), []byte(q.Get("state"))) || q.Get("code") == "" {
		http.Redirect(w, r, assetSitePrefix+"?error=state", http.StatusFound)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: assetSiteState, Path: assetSitePrefix, MaxAge: -1})
	du, err := s.oauth.User(r.Context(), q.Get("code"))
	if err != nil {
		s.logger.WithField("error", err).Warn("asset site: Discord sign-in failed")
		http.Redirect(w, r, assetSitePrefix+"?error=discord", http.StatusFound)
		return
	}
	s.finishLogin(w, r, du)
}

func (s *AssetSite) finishLogin(w http.ResponseWriter, r *http.Request, du siteMember) {
	userID, err := s.dir.UserByDiscordID(r.Context(), du.DiscordID)
	if err != nil || uuid.FromStringOrNil(userID).IsNil() {
		http.Redirect(w, r, assetSitePrefix+"?error=no_account", http.StatusFound)
		return
	}
	s.setSession(w, r, siteUser{UserID: userID, DiscordID: du.DiscordID, Name: du.Name, Avatar: du.AvatarURL})
	s.logger.WithFields(map[string]any{"uid": userID, "discord_id": du.DiscordID}).Info("asset site: signed in")
	http.Redirect(w, r, assetSitePrefix, http.StatusFound)
}

func (s *AssetSite) dev(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if !s.devLogin || ip == nil || !ip.IsLoopback() || proxiedRequest(r) {
		http.NotFound(w, r)
		return
	}
	id := r.URL.Query().Get("discord_id")
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		cdnError(w, http.StatusBadRequest, "discord_id must be a Discord user id")
		return
	}
	s.finishLogin(w, r, siteMember{DiscordID: id, Name: "dev " + id})
}

func (s *AssetSite) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: assetSiteCookie, Path: assetSitePrefix, MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

// ---- API ----

type siteCtx struct {
	user  *siteUser
	guild *siteGuild
}

func (s *AssetSite) api(w http.ResponseWriter, r *http.Request, rest string) {
	u, ok := s.user(r)
	if !ok {
		cdnError(w, http.StatusUnauthorized, "sign in first")
		return
	}
	if r.Method != http.MethodGet && r.Header.Get(assetSiteCSRFHeader) != "1" {
		cdnError(w, http.StatusForbidden, "missing "+assetSiteCSRFHeader+" header")
		return
	}
	ctx := r.Context()
	if rest == "me" && r.Method == http.MethodGet {
		guilds, err := s.dir.ManagedGuilds(ctx, u.UserID, u.DiscordID)
		if err != nil {
			cdnError(w, http.StatusInternalServerError, "could not list your guilds")
			return
		}
		cdnJSON(w, http.StatusOK, map[string]any{
			"user":   map[string]string{"user_id": u.UserID, "discord_id": u.DiscordID, "name": u.Name, "avatar_url": u.Avatar},
			"guilds": guilds, "kinds": assetKindList(), "rarities": assetRarities, "role": atlasCDNManagerRole,
			"poster": map[string]int{"width": assetPosterW, "height": assetPosterH},
		})
		return
	}
	// guilds/<group id>/...
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[0] != "guilds" {
		http.NotFound(w, r)
		return
	}
	guilds, err := s.dir.ManagedGuilds(ctx, u.UserID, u.DiscordID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "could not list your guilds")
		return
	}
	i := slices.IndexFunc(guilds, func(g siteGuild) bool { return g.GroupID == parts[1] })
	if i < 0 {
		cdnError(w, http.StatusForbidden, "you are not an "+atlasCDNManagerRole+" of this guild")
		return
	}
	sc := siteCtx{user: u, guild: &guilds[i]}
	switch tail := strings.Join(parts[2:], "/"); {
	case tail == "assets" && r.Method == http.MethodGet:
		s.listGuild(w, r, sc)
	case tail == "upload" && r.Method == http.MethodPost:
		s.upload(w, r, sc)
	case tail == "cosmetics" && r.Method == http.MethodPost:
		s.createCosmetic(w, r, sc)
	case tail == "poster" && r.Method == http.MethodPost:
		s.setPoster(w, r, sc)
	case tail == "index" && r.Method == http.MethodGet:
		s.index(w, r, sc)
	case tail == "stock" && r.Method == http.MethodGet:
		s.stockList(w, r, sc)
	case len(parts) == 5 && parts[2] == "stock" && parts[4] == "grants" && r.Method == http.MethodPost:
		s.stockGrant(w, r, sc, parts[3])
	case tail == "members" && r.Method == http.MethodGet:
		s.members(w, r, sc)
	case len(parts) == 4 && parts[2] == "assets" && r.Method == http.MethodDelete:
		s.deleteAsset(w, r, sc, parts[3])
	case len(parts) == 5 && parts[2] == "assets" && parts[4] == "everyone" && r.Method == http.MethodPost:
		s.setEveryone(w, r, sc, parts[3])
	case len(parts) == 5 && parts[2] == "assets" && parts[4] == "share" && r.Method == http.MethodPost:
		s.share(w, r, sc, parts[3])
	case len(parts) == 5 && parts[2] == "assets" && parts[4] == "grants" && r.Method == http.MethodPost:
		s.grant(w, r, sc, parts[3])
	case len(parts) == 4 && parts[2] == "catalog" && r.Method == http.MethodPost:
		s.addShared(w, r, sc, parts[3])
	default:
		http.NotFound(w, r)
	}
}

type siteKind struct {
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Art       bool   `json:"art"`
	MinColors int    `json:"min_colors"`
	MaxColors int    `json:"max_colors"`
	ArtHint   string `json:"art_hint,omitempty"`
}

func assetKindList() []siteKind {
	out := []siteKind{}
	for _, k := range []string{"decal", "pattern", "tag", "banner", "medal", "pip", "tint", "emissive"} {
		d := assetKinds[k]
		out = append(out, siteKind{Kind: k, Label: d.Label, Art: d.Art, MinColors: d.Colors[0], MaxColors: d.Colors[1], ArtHint: d.ArtHint})
	}
	return out
}

func readSiteJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, atlasCDNMaxJSON)).Decode(v)
}

// sitePanelAsset is one asset as the website shows it.
type sitePanelAsset struct {
	CDNAsset
	PreviewURL  string     `json:"preview_url"`
	ImageURL    string     `json:"image_url,omitempty"`
	OwnerGuild  string     `json:"owner_guild"`
	Own         bool       `json:"own"`
	Added       bool       `json:"added"`
	GuildGrants []CDNGrant `json:"guild_grants"`
	Bytes       int64      `json:"bytes"`
}

func (s *AssetSite) panelAsset(ctx context.Context, a CDNAsset, groupID string, allow CDNAllow) sitePanelAsset {
	p := sitePanelAsset{CDNAsset: a, PreviewURL: atlasCDNPrefix + "files/" + a.PreviewSHA256, Own: a.GuildID == groupID,
		Added: allow.allows(a), GuildGrants: a.Grants[groupID]}
	if a.ImageSHA256 != "" {
		p.ImageURL = atlasCDNPrefix + "files/" + a.ImageSHA256
	}
	if p.GuildGrants == nil {
		p.GuildGrants = []CDNGrant{}
	}
	if a.GuildID == atlasCDNGlobal {
		p.OwnerGuild = "Echo VR (global)"
	} else {
		p.OwnerGuild = s.dir.GuildName(ctx, a.GuildID)
	}
	for _, f := range a.Files {
		p.Bytes += f.Size
	}
	p.Grants = nil // other guilds' grants are not this guild's business
	return p
}

func (s *AssetSite) listGuild(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	ctx := r.Context()
	assets, err := s.cdn.store.Assets(ctx)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	allow, err := s.cdn.store.Allow(ctx, sc.guild.GroupID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	sort.Slice(assets, func(i, j int) bool { return assets[i].UpdatedAt.After(assets[j].UpdatedAt) })
	own, catalog := []sitePanelAsset{}, []sitePanelAsset{}
	for _, a := range assets {
		switch {
		case a.GuildID == sc.guild.GroupID:
			own = append(own, s.panelAsset(ctx, a, sc.guild.GroupID, allow))
		case a.Shared || allow.allows(a):
			catalog = append(catalog, s.panelAsset(ctx, a, sc.guild.GroupID, allow))
		}
	}
	cdnJSON(w, http.StatusOK, map[string]any{"guild": sc.guild, "own": own, "catalog": catalog})
}

// upload: one chunk of a PNG (?sha256=&size=&offset=), stored like any CDN file.
func (s *AssetSite) upload(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	q := r.URL.Query()
	sha := q.Get("sha256")
	size, err1 := strconv.ParseInt(q.Get("size"), 10, 64)
	offset, err2 := strconv.ParseInt(q.Get("offset"), 10, 64)
	if !atlasCDNSHAPattern.MatchString(sha) || err1 != nil || err2 != nil || size <= 0 || size > texMaxPNGBytes || offset < 0 || offset >= size {
		cdnError(w, http.StatusBadRequest, fmt.Sprintf("sha256 (64 hex), size 1..%d and 0 <= offset < size", texMaxPNGBytes))
		return
	}
	s.cdn.appendChunk(w, r, sc.user.UserID, sha, size, offset)
}

// loadPNG reads an uploaded PNG and decodes it.
func (s *AssetSite) loadPNG(sha string) ([]byte, error) {
	b, err := s.cdn.readFile(sha, texMaxPNGBytes)
	if err != nil {
		return nil, err
	}
	if len(b) < len(pngMagic) || !slices.Equal(b[:len(pngMagic)], pngMagic) {
		return nil, errors.New("is not a PNG")
	}
	return b, nil
}

// textureFiles converts a picture into its four CDN files (PC + Quest, descriptor + payload) under `name`.
func (s *AssetSite) textureFiles(ctx context.Context, pic []byte, fit texFit, name string, srgb bool) ([]CDNFile, map[string]string, error) {
	img, err := decodePNG(pic)
	if err != nil {
		return nil, nil, err
	}
	img = fitImage(img, fit)
	pc := EncodePCTexture(img, srgb)
	quest := EncodeQuestTexture(ctx, img, s.astcenc)
	files := []CDNFile{}
	for _, part := range []struct {
		platform, typ string
		b             []byte
	}{
		{"pc", texTypePCDescriptor, pc.Descriptor}, {"pc", texTypePCPayload, pc.Payload},
		{"quest", texTypeQuestDescriptor, quest.Descriptor}, {"quest", texTypeQuestPayload, quest.Payload},
	} {
		sha, err := s.cdn.storeBytes(part.b)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, CDNFile{Platform: part.platform, Type: part.typ, Name: name, SHA256: sha, Size: int64(len(part.b))})
	}
	conv := map[string]string{
		"pc":    fmt.Sprintf("%s %dx%d", pc.Encoder, pc.Width, pc.Height),
		"quest": fmt.Sprintf("%s %dx%d", quest.Encoder, quest.Width, quest.Height),
	}
	return files, conv, nil
}

func symHex(s string) string { return fmt.Sprintf("%016x", uint64(evr.ToSymbol(s))) }

// itemSourceLine: the line under the item's name in the booth (where it comes from), at most 63 bytes. The game's
// own lines are "Level 12", "Echo Pass", "Store Item"...; without one it shows "Unhandled item assignment".
func itemSourceLine(guildName string) string {
	const suffix = " Item"
	name := strings.TrimSpace(guildName)
	if name == "" {
		return "Guild Item"
	}
	for len(name)+len(suffix) > 63 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(name) + suffix
}

// itemInternalName: rwd_<kind>_g<first 8 of the guild id>_<slug>, at most 63 bytes (the catalog's limit).
func itemInternalName(prefix, groupID, title string) string {
	slug := strings.Trim(assetSlugPattern.ReplaceAllString(strings.ToLower(title), "_"), "_")
	if slug == "" {
		slug = "item"
	}
	base := fmt.Sprintf("%s_g%s_", prefix, strings.ReplaceAll(groupID, "-", "")[:8])
	if len(base)+len(slug) > 63 {
		slug = strings.TrimRight(slug[:63-len(base)], "_")
	}
	return base + slug
}

type siteCosmeticRequest struct {
	Kind        string       `json:"kind"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Rarity      string       `json:"rarity"`
	ImageSHA256 string       `json:"image_sha256"`
	ThumbSHA256 string       `json:"thumbnail_sha256"`
	Colors      [][3]float32 `json:"colors"`
	Shared      bool         `json:"shared"`
	Everyone    bool         `json:"everyone"` // every player owns it
}

func (s *AssetSite) createCosmetic(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	var req siteCosmeticRequest
	if err := readSiteJSON(r, &req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	kind, ok := assetKinds[req.Kind]
	req.Name, req.Description = strings.TrimSpace(req.Name), strings.TrimSpace(req.Description)
	switch {
	case !ok:
		cdnError(w, http.StatusBadRequest, "kind must be decal, pattern, tag, banner, medal, pip, tint or emissive")
		return
	case req.Name == "" || len(req.Name) > 63:
		cdnError(w, http.StatusBadRequest, "name must be 1-63 bytes (the game's limit)")
		return
	case len(req.Description) > 63:
		cdnError(w, http.StatusBadRequest, "description must be at most 63 bytes (the game's limit)")
		return
	case !slices.Contains(assetRarities, req.Rarity):
		cdnError(w, http.StatusBadRequest, "rarity must be one of "+strings.Join(assetRarities, ", "))
		return
	case kind.Art && req.ImageSHA256 == "":
		cdnError(w, http.StatusBadRequest, "upload the item's PNG")
		return
	case !kind.Art && (len(req.Colors) < kind.Colors[0] || len(req.Colors) > kind.Colors[1]):
		cdnError(w, http.StatusBadRequest, fmt.Sprintf("a %s takes %d-%d colours", req.Kind, kind.Colors[0], kind.Colors[1]))
		return
	case kind.Art && req.ThumbSHA256 == "":
		cdnError(w, http.StatusBadRequest, "upload a thumbnail PNG")
		return
	}
	for _, c := range req.Colors {
		for _, v := range c {
			if v < 0 || v > 1 {
				cdnError(w, http.StatusBadRequest, "colour channels are 0..1")
				return
			}
		}
	}
	ctx := r.Context()
	internal := itemInternalName(kind.Prefix, sc.guild.GroupID, req.Name)
	assetID := strings.ReplaceAll(internal, "_", "-")
	if existing, err := s.cdn.store.Asset(ctx, assetID); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	} else if existing != nil {
		cdnError(w, http.StatusConflict, "this guild already has an item named like that; pick another name")
		return
	}

	// Thumbnail: the uploaded PNG, else (colour items) a swatch.
	var thumb []byte
	var err error
	if req.ThumbSHA256 != "" {
		if thumb, err = s.loadPNG(req.ThumbSHA256); err != nil {
			cdnError(w, http.StatusBadRequest, "thumbnail "+err.Error())
			return
		}
	} else {
		thumb = colourItemIcon(req.Kind, req.Colors)
	}
	thumbSHA, err := s.cdn.storeBytes(thumb)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	iconName := symHex(internal + "_icon")
	files, conv, err := s.textureFiles(ctx, thumb, texFit{W: assetThumbSide, H: assetThumbSide, Cover: true}, iconName, true)
	if err != nil {
		cdnError(w, http.StatusBadRequest, "thumbnail: "+err.Error())
		return
	}
	spec := map[string]any{
		"template": kind.Template, "internal_name": internal, "display_name": req.Name, "description": req.Description,
		"rarity": symHex(req.Rarity), "thumbnail": iconName, "source": itemSourceLine(sc.guild.Name),
	}
	conversion := map[string]string{"thumbnail_pc": conv["pc"], "thumbnail_quest": conv["quest"]}
	if kind.Art {
		art, err := s.loadPNG(req.ImageSHA256)
		if err != nil {
			cdnError(w, http.StatusBadRequest, "item PNG "+err.Error())
			return
		}
		texName := symHex(internal)
		artFiles, artConv, err := s.textureFiles(ctx, art, kind.Fit, texName, req.Kind != "pattern")
		if err != nil {
			cdnError(w, http.StatusBadRequest, "item PNG: "+err.Error())
			return
		}
		files = append(files, artFiles...)
		conversion["pc"], conversion["quest"] = artConv["pc"], artConv["quest"]
		spec["texture"] = texName
	} else {
		spec["colors"] = req.Colors
	}
	specJSON, _ := json.Marshal(spec)
	specSHA, err := s.cdn.storeBytes(specJSON)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	files = append(files, CDNFile{Platform: "", Type: atlasCDNItemType, Name: symHex(internal), SHA256: specSHA, Size: int64(len(specJSON))})
	asset := CDNAsset{
		AssetID: assetID, GuildID: sc.guild.GroupID, Kind: "cosmetic", Title: req.Name, Description: req.Description,
		PreviewSHA256: thumbSHA, ImageSHA256: req.ImageSHA256, Files: files, CreatedBy: sc.user.UserID, UpdatedAt: s.now().UTC(),
		Shared: req.Shared, Conversion: conversion,
		Item: &CDNItem{Kind: req.Kind, InternalName: internal, Template: kind.Template, Rarity: req.Rarity, Colors: req.Colors, Everyone: req.Everyone},
	}
	if err := s.cdn.store.PutAsset(ctx, asset); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.cdn.bump(ctx)
	if req.Everyone {
		s.refreshEveryone(ctx)
		s.dir.RefreshAllProfiles()
	}
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "guild": sc.guild.GroupID, "item": internal, "kind": req.Kind, "everyone": req.Everyone}).Info("asset site: cosmetic created")
	allow, _ := s.cdn.store.Allow(ctx, sc.guild.GroupID)
	cdnJSON(w, http.StatusOK, s.panelAsset(ctx, asset, sc.guild.GroupID, allow))
}

type sitePosterRequest struct {
	ImageSHA256 string `json:"image_sha256"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Shared      bool   `json:"shared"`
}

// setPoster makes (or replaces) the guild's lobby poster: the texture evr_lobby_poster, 2048 x 1024.
func (s *AssetSite) setPoster(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	var req sitePosterRequest
	if err := readSiteJSON(r, &req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Title, req.Description = strings.TrimSpace(req.Title), strings.TrimSpace(req.Description)
	if req.Title == "" {
		req.Title = sc.guild.Name + " lobby poster"
	}
	if len(req.Title) > 128 || len(req.Description) > 2048 {
		cdnError(w, http.StatusBadRequest, "title is at most 128 bytes, description at most 2048")
		return
	}
	pic, err := s.loadPNG(req.ImageSHA256)
	if err != nil {
		cdnError(w, http.StatusBadRequest, "poster PNG "+err.Error())
		return
	}
	ctx := r.Context()
	files, conv, err := s.textureFiles(ctx, pic, texFit{W: assetPosterW, H: assetPosterH, Cover: true}, symHex(assetLobbyPoster), true)
	if err != nil {
		cdnError(w, http.StatusBadRequest, "poster PNG: "+err.Error())
		return
	}
	asset := CDNAsset{
		AssetID: "poster-" + strings.ReplaceAll(sc.guild.GroupID, "-", "")[:12], GuildID: sc.guild.GroupID, Kind: "poster",
		Title: req.Title, Description: req.Description, PreviewSHA256: req.ImageSHA256, ImageSHA256: req.ImageSHA256,
		Files: files, CreatedBy: sc.user.UserID, UpdatedAt: s.now().UTC(), Shared: req.Shared, Conversion: conv,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.cdn.store.PutAsset(ctx, asset); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.cdn.bump(ctx)
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "guild": sc.guild.GroupID}).Info("asset site: lobby poster set")
	allow, _ := s.cdn.store.Allow(ctx, sc.guild.GroupID)
	cdnJSON(w, http.StatusOK, s.panelAsset(ctx, asset, sc.guild.GroupID, allow))
}

func (s *AssetSite) ownAsset(w http.ResponseWriter, r *http.Request, sc siteCtx, id string) *CDNAsset {
	a, err := s.cdn.store.Asset(r.Context(), id)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return nil
	}
	if a == nil || a.GuildID != sc.guild.GroupID {
		cdnError(w, http.StatusNotFound, "no such asset in this guild")
		return nil
	}
	return a
}

func (s *AssetSite) deleteAsset(w http.ResponseWriter, r *http.Request, sc siteCtx, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.ownAsset(w, r, sc, id)
	if a == nil {
		return
	}
	if err := s.cdn.store.DeleteAsset(r.Context(), id); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.cdn.bump(r.Context())
	s.refreshEveryone(r.Context())
	if a.Item != nil && a.Item.Everyone {
		s.dir.RefreshAllProfiles() // nobody owns it any more
	}
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "asset_id": id}).Info("asset site: asset deleted")
	w.WriteHeader(http.StatusNoContent)
}

func (s *AssetSite) share(w http.ResponseWriter, r *http.Request, sc siteCtx, id string) {
	var req struct {
		Shared bool `json:"shared"`
	}
	if err := readSiteJSON(r, &req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.ownAsset(w, r, sc, id)
	if a == nil {
		return
	}
	a.Shared = req.Shared
	if err := s.cdn.store.PutAsset(r.Context(), *a); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	cdnJSON(w, http.StatusOK, map[string]any{"asset_id": id, "shared": a.Shared})
}

// addShared adds (or removes) another guild's shared asset to this guild's index.
func (s *AssetSite) addShared(w http.ResponseWriter, r *http.Request, sc siteCtx, id string) {
	var req struct {
		Added bool `json:"added"`
	}
	if err := readSiteJSON(r, &req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	ctx := r.Context()
	a, err := s.cdn.store.Asset(ctx, id)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	allow, err := s.cdn.store.Allow(ctx, sc.guild.GroupID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	// Adding needs a shared asset of another guild; removing works for anything on the list (even if unshared since).
	if req.Added && (a == nil || !a.Shared || a.GuildID == sc.guild.GroupID) {
		cdnError(w, http.StatusNotFound, "no such shared asset")
		return
	}
	allow.GuildID = sc.guild.GroupID
	allow.Assets = setMember(allow.Assets, id, req.Added)
	if err := s.cdn.store.PutAllow(ctx, allow); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.cdn.bump(ctx)
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "guild": sc.guild.GroupID, "asset_id": id, "added": req.Added}).Info("asset site: shared asset added/removed")
	cdnJSON(w, http.StatusOK, map[string]any{"asset_id": id, "added": req.Added})
}

func (s *AssetSite) members(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 32 {
		cdnJSON(w, http.StatusOK, map[string]any{"members": []siteMember{}})
		return
	}
	m, err := s.dir.SearchMembers(r.Context(), sc.guild.GroupID, q)
	if err != nil {
		cdnError(w, http.StatusBadGateway, "could not search the guild's members")
		return
	}
	cdnJSON(w, http.StatusOK, map[string]any{"members": m})
}

// grant gives a cosmetic (own, or another guild's that this guild added) to a guild member, or takes it back.
func (s *AssetSite) grant(w http.ResponseWriter, r *http.Request, sc siteCtx, id string) {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.cdn.store.Asset(ctx, id)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	allow, err := s.cdn.store.Allow(ctx, sc.guild.GroupID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	if a == nil || a.Item == nil || (a.GuildID != sc.guild.GroupID && !allow.allows(*a)) {
		cdnError(w, http.StatusNotFound, "no such cosmetic in this guild")
		return
	}
	if !s.dir.IsMember(ctx, sc.guild.GroupID, req.UserID) {
		cdnError(w, http.StatusBadRequest, "that player is not a member of this guild")
		return
	}
	if err := s.dir.SetOwned(ctx, req.UserID, a.Item.InternalName, req.Owned); err != nil {
		cdnError(w, http.StatusInternalServerError, "could not update the player's items")
		return
	}
	if a.Grants == nil {
		a.Grants = map[string][]CDNGrant{}
	}
	list := slices.DeleteFunc(a.Grants[sc.guild.GroupID], func(g CDNGrant) bool { return g.UserID == req.UserID })
	if req.Owned {
		list = append(list, CDNGrant{UserID: req.UserID, DiscordID: req.DiscordID, Name: req.Name, At: s.now().UTC()})
	}
	a.Grants[sc.guild.GroupID] = list
	if err := s.cdn.store.PutAsset(ctx, *a); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "guild": sc.guild.GroupID, "item": a.Item.InternalName, "target": req.UserID, "owned": req.Owned}).Info("asset site: cosmetic grant changed")
	cdnJSON(w, http.StatusOK, map[string]any{"asset_id": id, "grants": list})
}

// index: the guild's signed index as EVR-Runtime gets it, plus whether its signature checks out.
func (s *AssetSite) index(w http.ResponseWriter, r *http.Request, sc siteCtx) {
	env, err := s.cdn.signedIndex(r.Context(), sc.guild.GroupID)
	if err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	var idx cdnIndex
	_ = json.Unmarshal([]byte(env.Index), &idx)
	cdnJSON(w, http.StatusOK, map[string]any{
		"index": idx, "envelope": env, "public_key": s.cdn.PublicKey(),
		"signature_ok": verifyCDNEnvelope(env, s.cdn.key.Public().(ed25519.PublicKey)),
	})
}

// ---- atlas implementations: Discord roles, OAuth, the directory ----

// discordRoleChecker answers "does this member hold a role named X" from the bot's state, else the REST API,
// cached for a minute.
type discordRoleChecker struct {
	dg    *discordgo.Session
	mu    sync.Mutex
	cache map[string]roleCacheEntry
}

type roleCacheEntry struct {
	ok  bool
	exp time.Time
}

func newDiscordRoleChecker(dg *discordgo.Session) *discordRoleChecker {
	return &discordRoleChecker{dg: dg, cache: map[string]roleCacheEntry{}}
}

func (c *discordRoleChecker) HasRole(guildID, discordID, roleName string) bool {
	if c == nil || c.dg == nil || guildID == "" || discordID == "" {
		return false
	}
	key := guildID + "/" + discordID + "/" + strings.ToLower(roleName)
	c.mu.Lock()
	if e, ok := c.cache[key]; ok && time.Now().Before(e.exp) {
		c.mu.Unlock()
		return e.ok
	}
	c.mu.Unlock()
	ok := c.lookup(guildID, discordID, roleName)
	c.mu.Lock()
	c.cache[key] = roleCacheEntry{ok: ok, exp: time.Now().Add(time.Minute)}
	c.mu.Unlock()
	return ok
}

func (c *discordRoleChecker) lookup(guildID, discordID, roleName string) bool {
	member, err := c.dg.State.Member(guildID, discordID)
	if err != nil || member == nil {
		if member, err = c.dg.GuildMember(guildID, discordID); err != nil || member == nil {
			return false
		}
	}
	var all []*discordgo.Role
	for _, id := range member.Roles {
		role, err := c.dg.State.Role(guildID, id)
		if err != nil || role == nil {
			if all == nil {
				if all, err = c.dg.GuildRoles(guildID); err != nil {
					return false
				}
			}
			for _, r := range all {
				if r.ID == id {
					role = r
				}
			}
		}
		if role != nil && strings.EqualFold(strings.TrimSpace(role.Name), roleName) {
			return true
		}
	}
	return false
}

type discordAppOAuth struct {
	clientID, clientSecret, redirect string
	logger                           runtime.Logger
}

func (o discordAppOAuth) Configured() bool {
	return o.clientID != "" && o.clientSecret != "" && o.redirect != ""
}

func (o discordAppOAuth) AuthURL(state string) string {
	v := url.Values{"client_id": {o.clientID}, "redirect_uri": {o.redirect}, "response_type": {"code"},
		"scope": {"identify"}, "state": {state}, "prompt": {"none"}}
	return "https://discord.com/oauth2/authorize?" + v.Encode()
}

func (o discordAppOAuth) User(ctx context.Context, code string) (siteMember, error) {
	tok, err := ExchangeCodeForAccessToken(o.logger, code, o.clientID, o.clientSecret, o.redirect)
	if err != nil {
		return siteMember{}, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://discord.com/api/v10/users/@me", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return siteMember{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return siteMember{}, fmt.Errorf("discord users/@me: %s", resp.Status)
	}
	var u struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		GlobalName string `json:"global_name"`
		Avatar     string `json:"avatar"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&u); err != nil || u.ID == "" {
		return siteMember{}, errors.New("discord users/@me: bad reply")
	}
	m := siteMember{DiscordID: u.ID, Name: u.GlobalName}
	if m.Name == "" {
		m.Name = u.Username
	}
	if u.Avatar != "" {
		m.AvatarURL = fmt.Sprintf("https://cdn.discordapp.com/avatars/%s/%s.png?size=64", u.ID, u.Avatar)
	}
	return m, nil
}

type nkAssetDirectory struct {
	nk    runtime.NakamaModule
	db    *sql.DB
	dg    *discordgo.Session
	roles *discordRoleChecker
}

func (d nkAssetDirectory) UserByDiscordID(ctx context.Context, discordID string) (string, error) {
	return GetUserIDByDiscordID(ctx, d.db, discordID)
}

func (d nkAssetDirectory) ManagedGuilds(ctx context.Context, userID, discordID string) ([]siteGuild, error) {
	isOp, _ := CheckSystemGroupMembership(ctx, d.db, userID, GroupGlobalOperators)
	groups, err := GuildUserGroupsList(ctx, d.nk, nil, userID)
	if err != nil {
		return nil, err
	}
	out := []siteGuild{}
	for id, gg := range groups {
		why := ""
		switch {
		case d.roles.HasRole(gg.GuildID, discordID, atlasCDNManagerRole):
			why = "asset_manager"
		case gg.IsOwner(userID):
			why = "owner"
		case gg.IsAuditor(userID):
			why = "auditor"
		case isOp:
			why = "global_operator"
		default:
			continue
		}
		g := siteGuild{GroupID: id, GuildID: gg.GuildID, Name: gg.Name(), Why: why}
		if d.dg != nil {
			if dgg, err := d.dg.State.Guild(gg.GuildID); err == nil && dgg != nil && dgg.Icon != "" {
				g.IconURL = fmt.Sprintf("https://cdn.discordapp.com/icons/%s/%s.png?size=96", gg.GuildID, dgg.Icon)
			}
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (d nkAssetDirectory) GuildName(ctx context.Context, groupID string) string {
	groups, err := d.nk.GroupsGetId(ctx, []string{groupID})
	if err != nil || len(groups) == 0 {
		return "another guild"
	}
	return groups[0].Name
}

func (d nkAssetDirectory) SearchMembers(ctx context.Context, groupID, query string) ([]siteMember, error) {
	gg, err := GuildGroupLoad(ctx, d.nk, groupID)
	if err != nil || d.dg == nil {
		return nil, errors.New("guild unavailable")
	}
	found, err := d.dg.GuildMembersSearch(gg.GuildID, query, 25)
	if err != nil {
		return nil, err
	}
	out := []siteMember{}
	for _, m := range found {
		if m.User == nil || m.User.Bot {
			continue
		}
		m.GuildID = gg.GuildID // search results leave it empty, which breaks server-avatar URLs
		sm := siteMember{DiscordID: m.User.ID, Name: m.DisplayName(), AvatarURL: m.AvatarURL("64")}
		// The search is of the Discord server's members, so a linked Atlas account is enough. GuildGroup.IsMember
		// only checks the guild's "member" role, which owners and many players do not hold.
		if uid, err := GetUserIDByDiscordID(ctx, d.db, m.User.ID); err == nil && uid != "" {
			sm.UserID = uid
		}
		out = append(out, sm)
	}
	return out, nil
}

func (d nkAssetDirectory) IsMember(ctx context.Context, groupID, userID string) bool {
	gg, err := GuildGroupLoad(ctx, d.nk, groupID)
	if err != nil {
		return false
	}
	if gg.IsMember(userID) {
		return true
	}
	// In the guild's Atlas group (owner, admin or member)?
	if groups, _, err := d.nk.UserGroupsList(ctx, userID, 100, nil, ""); err == nil {
		for _, g := range groups {
			if g.GetGroup().GetId() == groupID && g.GetState().GetValue() <= int32(api.UserGroupList_UserGroup_MEMBER) {
				return true
			}
		}
	}
	// In the Discord server?
	if d.dg == nil {
		return false
	}
	discordID, err := GetDiscordIDByUserID(ctx, d.db, userID)
	if err != nil || discordID == "" {
		return false
	}
	if d.dg.State != nil {
		if _, err := d.dg.State.Member(gg.GuildID, discordID); err == nil {
			return true
		}
	}
	_, err = d.dg.GuildMember(gg.GuildID, discordID)
	return err == nil
}

// SetOwned sets the wallet keys cosmetic:arena:<item> and cosmetic:combat:<item> to 1 (owned) or 0.
func (d nkAssetDirectory) SetOwned(ctx context.Context, userID, item string, owned bool) error {
	account, err := d.nk.AccountGetId(ctx, userID)
	if err != nil {
		return err
	}
	wallet := map[string]int64{}
	_ = json.Unmarshal([]byte(account.Wallet), &wallet)
	want := int64(0)
	if owned {
		want = 1
	}
	changes := map[string]int64{}
	for _, mode := range []string{"arena", "combat"} {
		k := "cosmetic:" + mode + ":" + item
		if delta := want - wallet[k]; delta != 0 {
			changes[k] = delta
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if _, _, err = d.nk.WalletUpdate(ctx, userID, changes, map[string]any{"source": "asset_site"}, true); err != nil {
		return err
	}
	// The player may be in game: their booth shows the change now (evr_profile_live.go).
	if gonk, ok := d.nk.(*RuntimeGoNakamaModule); ok {
		go RefreshPlayerProfile(context.Background(), gonk, userID)
	}
	return nil
}

// RefreshAllProfiles: an item became (or stopped being) owned by everyone; every player in game gets their profile.
func (d nkAssetDirectory) RefreshAllProfiles() {
	if gonk, ok := d.nk.(*RuntimeGoNakamaModule); ok {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			RefreshAllProfiles(ctx, gonk)
		}()
	}
}

// RegisterAssetSite registers /evr/assets/.
func RegisterAssetSite(logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, vars map[string]string, initializer runtime.Initializer, cdn *AtlasCDN, roles *discordRoleChecker, dg *discordgo.Session) error {
	key := []byte(vars["EVR_ASSETS_SESSION_KEY"])
	if len(key) == 0 {
		gonk, ok := nk.(*RuntimeGoNakamaModule)
		if !ok {
			return errors.New("asset site needs the Go runtime module")
		}
		sum := sha256.Sum256([]byte("evr-assets-site/" + gonk.config.GetSession().EncryptionKey))
		key = sum[:]
	}
	clientID := vars["DISCORD_CLIENT_ID"]
	if clientID == "" && dg != nil && dg.State != nil && dg.State.User != nil {
		clientID = dg.State.User.ID // a bot's user id is its application id
	}
	redirect := vars["EVR_ASSETS_REDIRECT_URI"]
	if redirect == "" && vars["EVR_ASSETS_PUBLIC_URL"] != "" {
		redirect = strings.TrimRight(vars["EVR_ASSETS_PUBLIC_URL"], "/") + assetSitePrefix + "auth/callback"
	}
	oauth := discordAppOAuth{clientID: clientID, clientSecret: vars["DISCORD_CLIENT_SECRET"], redirect: redirect, logger: logger}
	dir := nkAssetDirectory{nk: nk, db: db, dg: dg, roles: roles}
	dev := vars["EVR_ASSETS_DEV_LOGIN"] == "1"
	site := NewAssetSite(cdn, dir, oauth, key, dev, vars[astcencEnv], logger)
	stockDir := vars[assetStockEnv]
	if stockDir == "" {
		stockDir = "catalog"
	}
	if c, err := loadStockCatalog(stockDir, isDefaultCosmetic); err != nil {
		logger.WithField("dir", stockDir).Warn("asset site: no stock catalogue (" + err.Error() + "); the All cosmetics tab stays empty")
	} else {
		site.stock = c
		logger.WithFields(map[string]any{"dir": stockDir, "items": len(c.items)}).Info("asset site: stock catalogue loaded")
	}
	catalogDir, err := startCosmeticCatalog(context.Background(), vars, logger, dir.RefreshAllProfiles)
	if err != nil {
		return err
	}
	site.catalogDir = catalogDir
	site.posterPacks = posterPacks(vars)
	site.applyStockFixes(context.Background(), vars[stockFixEnv] != "0")
	site.refreshEveryone(context.Background())
	logger.WithFields(map[string]any{"oauth": oauth.Configured(), "dev_login": dev, "astcenc": vars[astcencEnv] != ""}).Info("asset site serving " + assetSitePrefix)
	if dev {
		logger.Warn("asset site: EVR_ASSETS_DEV_LOGIN=1 lets loopback callers sign in as any Discord id; never on a public server")
	}
	if err := initializer.RegisterHttp(strings.TrimSuffix(assetSitePrefix, "/"), site.ServeHTTP, http.MethodGet); err != nil {
		return err
	}
	return initializer.RegisterHttp(assetSitePrefix+"{rest:.*}", site.ServeHTTP, http.MethodGet, http.MethodHead, http.MethodPost, http.MethodDelete)
}

// verifyCDNEnvelope checks the ATLAS signature of an envelope against a public key (what EVR-Runtime does).
func verifyCDNEnvelope(env cdnEnvelope, pub ed25519.PublicKey) bool {
	for _, s := range env.Sigs {
		sig, err := base64.StdEncoding.DecodeString(s.Sig)
		if err == nil && s.Key == atlasCDNSigKey && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, []byte(env.Index), sig) {
			return true
		}
	}
	return false
}
