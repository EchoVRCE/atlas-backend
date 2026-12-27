package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

const configCacheTTL = 5 * time.Minute

// configStorageRead is the storage read used by configRequest. It is a package
// variable so tests can substitute a counting stub without a live database;
// production always uses StorageReadObjects.
var configStorageRead = StorageReadObjects

// cachedConfigEntry holds the result of a storage read for a config Type. A
// negative result (json="") is cached too, so that a flood of requests with
// distinct client-supplied IDs for the same Type collapses to a single storage
// read instead of one read per packet (SEC-1 amplification).
type cachedConfigEntry struct {
	json   string
	expiry time.Time
}

// configCacheStore is a TTL'd cache keyed on the config Type only — the same key
// the storage read itself uses (Collection "Config:"+Type, Key Type; the read
// ignores ID). The previous implementation keyed the cache on the
// client-controlled Type+":"+ID, which let any remote caller holding the public
// ServerKey (a) miss the cache on every packet and force one DB read each, and
// (b) grow the cache without bound when a stored Config:<Type> object existed.
// Keying on Type is what removes both (SEC-1).
//
// The cache needs no size cap of its own: loadConfigJSON only ever calls put for
// Types that pass the evr.IsValidConfigType whitelist (the fixed ~4 types in
// evr.defaultConfigResources), so the map holds at most len(defaultConfigResources)
// entries no matter how the client varies Type or ID. (A former container/list
// LRU with a 256-entry cap sat behind that whitelist and was therefore
// unreachable — the cache could never exceed the whitelist size — so it was
// removed in favor of this plain map.)
type configCacheStore struct {
	mu      sync.Mutex
	entries map[string]*cachedConfigEntry
}

func newConfigCacheStore() *configCacheStore {
	return &configCacheStore{
		entries: make(map[string]*cachedConfigEntry),
	}
}

// get returns the cached entry for key if present and unexpired.
func (c *configCacheStore) get(key string) (*cachedConfigEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(entry.expiry) {
		delete(c.entries, key)
		return nil, false
	}
	return entry, true
}

// put stores entry under key.
func (c *configCacheStore) put(key string, entry *cachedConfigEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = entry
}

func (c *configCacheStore) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *configCacheStore) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*cachedConfigEntry)
}

var configCache = newConfigCacheStore()

// Test helpers (used by evr_pipeline_config_sec_test.go).
func clearConfigCacheForTest()   { configCache.clear() }
func configCacheLenForTest() int { return configCache.len() }

func (p *EvrPipeline) configRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	message, ok := in.(*evr.ConfigRequest)
	if !ok {
		return fmt.Errorf("expected *evr.ConfigRequest, got %T", in)
	}

	// Look up (and cache) the stored config for this Type. The lookup is keyed
	// on Type only — the client-supplied ID never touches the cache key or the
	// storage read — so distinct-ID floods for the same Type cost at most one
	// DB read (SEC-1).
	jsonResource, err := p.loadConfigJSON(ctx, logger, session, message.Type)
	if err != nil {
		// DB error: log and fall back to the default below.
		logger.Warn("failed to read config objects, falling back to default", zap.Error(err))
	}

	// Fall back to the built-in default if no valid stored entry was found. The
	// default is resolved per (Type, ID) and requires no DB access.
	if jsonResource == "" {
		jsonResource = evr.GetDefaultConfigResource(message.Type, message.ID)
	}

	if jsonResource == "" {
		logger.Warn("config resource not found", zap.String("type", message.Type), zap.String("id", message.ID))
		session.SendEvrUnrequire(evr.NewConfigFailure(message.Type, message.ID))
		return fmt.Errorf("config resource not found: type=%s id=%s", message.Type, message.ID)
	}

	// Parse the JSON resource into a generic map for re-serialization.
	resource := make(map[string]any)
	if err := json.Unmarshal([]byte(jsonResource), &resource); err != nil {
		// This should not happen for defaults; log and report.
		logger.Error("failed to parse config resource JSON",
			zap.String("type", message.Type), zap.Error(err))
		session.SendEvrUnrequire(evr.NewConfigFailure(message.Type, message.ID))
		return fmt.Errorf("failed to parse config JSON: type=%s: %w", message.Type, err)
	}

	// EVR-Runtime gives the lobby poster its own texture (AtlasCDN streams a guild's poster there).
	if message.Type == configBattlePassType && p.configClientRunsEVR(session) {
		applyRuntimeLobbyPoster(resource)
	}

	// Send the resource to the client.
	if err := session.SendEvrUnrequire(evr.NewConfigSuccess(message.Type, message.ID, resource)); err != nil {
		return fmt.Errorf("failed to send SNSConfigSuccess: %w", err)
	}
	return nil
}

// loadConfigJSON returns the stored config JSON for a Type, using the bounded
// TTL cache keyed on Type. On a cache miss it performs exactly one storage
// read and caches the result — including "no stored object" — so repeated
// requests for the same Type, regardless of the client-supplied ID, do not hit
// the database again. Transient DB errors are not cached so a real config can
// still appear once the database recovers.
func (p *EvrPipeline) loadConfigJSON(ctx context.Context, logger *zap.Logger, session *sessionWS, configType string) (string, error) {
	// Whitelist gate (SEC-1): only the small, fixed set of legitimate config
	// types may reach the cache or the storage read. configType is the fully
	// client-controlled message.Type; keying the cache on Type alone (the SEC-1
	// re-key) does not help when Type itself is unvalidated — an attacker sending
	// a unique Type per packet misses the cache every time, forcing one DB read
	// each (and, absent this gate, one cache entry per unique Type — unbounded
	// growth), which reproduces the exact per-packet DB amplification SEC-1 exists
	// to kill. Rejecting unrecognized
	// Types here — before the cache and before configStorageRead — makes an
	// unknown-Type flood cost zero DB reads. The valid set is
	// evr.IsValidConfigType, derived from the same table GetDefaultConfigResource
	// uses (single source of truth: server/evr/config_success.go).
	if !evr.IsValidConfigType(configType) {
		return "", nil
	}

	if entry, ok := configCache.get(configType); ok {
		return entry.json, nil
	}

	objs, err := configStorageRead(ctx, logger, session.pipeline.db, uuid.Nil, []*api.ReadStorageObjectId{
		{
			Collection: "Config:" + configType,
			Key:        configType,
			UserId:     uuid.Nil.String(),
		},
	})
	if err != nil {
		return "", err
	}

	entry := &cachedConfigEntry{expiry: time.Now().Add(configCacheTTL)}
	if len(objs.Objects) != 0 {
		jsonCandidate := objs.Objects[0].Value
		// Validate the stored JSON before using (and caching) it.
		var probe map[string]any
		if jsonErr := json.Unmarshal([]byte(jsonCandidate), &probe); jsonErr != nil {
			logger.Warn("stored config resource is invalid JSON, falling back to default",
				zap.String("type", configType), zap.Error(jsonErr))
		} else {
			entry.json = jsonCandidate
		}
	}

	configCache.put(configType, entry)
	return entry.json, nil
}

// The lobby poster and the menu's UPDATE card shared one texture: the stock configs name ui_mnu_news_latest in both
// main_menu's news.sentiment.texture (the card) and active_battle_pass_season's marketing.lobby_poster_start_texture
// and lobby_poster_upsell_texture (the poster). For an EVR-Runtime client the poster keys that name it are pointed at
// evr_lobby_poster instead: a texture the runtime mounts itself (stock art until the guild's AtlasCDN index serves
// one). Stock clients keep the stock names, since they cannot load evr_lobby_poster.
const (
	configBattlePassType      = "active_battle_pass_season"
	configNewsTexture         = "ui_mnu_news_latest"
	configRuntimeLobbyTexture = "evr_lobby_poster"
)

// configClientRunsEVR reports whether the game that asks for a config runs EVR-Runtime. The game asks on a connection of
// its own, which never logs in, so what it runs is read from the logins open from the same address (it logs in before it
// asks for the battle pass). Players who share an address cannot be told apart: one of them without EVR-Runtime is enough
// for the stock names, which every game can load. Only logins that succeeded count.
func (p *EvrPipeline) configClientRunsEVR(session *sessionWS) bool {
	if runs, known := loggedInWithEVR(session); known {
		return runs
	}
	if p.sessionRegistry == nil || session.clientIP == "" {
		return false
	}
	found, all := false, true
	p.sessionRegistry.Range(func(s Session) bool {
		if s.Format() != SessionFormatEVR || s.ClientIP() != session.clientIP {
			return true
		}
		if runs, known := loggedInWithEVR(s); known {
			found, all = true, all && runs
		}
		return all
	})
	return found && all
}

// loggedInWithEVR reports whether the session's login declared EVR-Runtime; known is false without a successful login.
// It reads loginKey, not loginPayload, which another session's login may be writing.
func loggedInWithEVR(s Session) (runs, known bool) {
	params, ok := LoadParams(s.Context())
	if !ok || params.loginKey == nil {
		return false, false
	}
	login := params.loginKey.Load()
	return login.RuntimeKind() == evr.RuntimeKindEVR, login != nil
}

// applyRuntimeLobbyPoster rewrites marketing.lobby_poster_*_texture values equal to ui_mnu_news_latest. It reports
// whether anything changed.
func applyRuntimeLobbyPoster(resource map[string]any) bool {
	marketing, ok := resource["marketing"].(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for _, k := range []string{"lobby_poster_start_texture", "lobby_poster_upsell_texture"} {
		if v, ok := marketing[k].(string); ok && v == configNewsTexture {
			marketing[k] = configRuntimeLobbyTexture
			changed = true
		}
	}
	return changed
}
