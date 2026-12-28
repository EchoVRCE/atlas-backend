package server

import (
	"context"
	"fmt"
	"sync"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

type SessionParameters struct {
	node          string     // The node name
	xpID          evr.EvrId  // The Cross-Platform ID
	loginSession  *sessionWS // The login session
	loginID       uuid.UUID  // The id the game names its login by, if logins are stored: the login session's, unless the login was given back (resumeLogin)
	restoring     bool       // The login is being given back (restoreLogin): Discord is asked nothing
	lobbySession  *sessionWS // The match session
	serverSession *sessionWS // The server session

	resumeMatch *runningMatch // The match this game server came back with, until it registers (gameServerResumeMatch)

	IsWebsocketAuthenticated bool   // The session was authenticated successfully via HTTP headers or query parameters
	authDiscordID            string // The Discord ID use for authentication
	authPassword             string // The Password use for authentication
	userDisplayNameOverride  string // The display name override (user-defined)

	externalServerAddr string // The external server address (IP:port)
	geoHashPrecision   int    // The geohash precision
	isVPN              bool   // The user is using a VPN
	ipInfo             IPInfo // The IPQS data

	supportedFeatures []string                          // features from the urlparam
	requiredFeatures  []string                          // required_features from the urlparam
	disableEncryption bool                              // The user has disabled encryption
	disableMAC        bool                              // The user has disabled MAC
	loginPayload      *evr.LoginProfile                 // The login payload
	loginKey          *atomic.Pointer[evr.LoginProfile] // The loginPayload whose EVRRuntime.LoginKey gets tokens: set only once the login has succeeded
	isGlobalDeveloper bool                              // The user is a developer
	isGlobalOperator  bool                              // The user is a moderator

	relayOutgoing       bool                // The user wants (some) outgoing messages relayed to them via discord
	enableAllRemoteLogs bool                // The user wants debug information
	serverTags          []string            // []string of the server tags
	serverGuilds        []string            // []string of the server guilds
	serverRegions       []string            // []string of the server regions
	defaultRegion       string              // The default region code for the server
	urlParameters       map[string][]string // The URL parameters

	profile                        *EVRProfile                           // The account
	matchmakingSettings            *MatchmakingSettings                  // The matchmaking settings
	guildGroups                    map[string]*GuildGroup                // map[string]*GuildGroup
	earlyQuitConfig                *atomic.Pointer[EarlyQuitPlayerState] // The early quit config
	isGoldNameTag                  *atomic.Bool                          // If this user should have a gold name tag
	lastMatchmakingError           *atomic.Error                         // The last matchmaking error
	fullMatches                    fullMatchRefusals                     // The full matches the client was last refused
	latencyHistory                 *atomic.Pointer[LatencyHistory]       // The latency history
	unreachableServers             *atomic.Pointer[UnreachableServers]   // Per-player unreachable game servers
	isIGPOpen                      *atomic.Bool                          // The user has IGPU open
	gameModeSuspensionsByGroupID   ActiveGuildEnforcements               // The active suspension records
	enforcementUserIDs             []string                              // User IDs (self + alts) used for enforcement journal queries
	addressOnlyAltIDs              []string                              // The alts among enforcementUserIDs whose suspensions refuse nobody: linked by internet addresses only
	addressOnlyAltTold             map[string]bool                       // The guilds (group IDs) that have been told in this session that such an alt was let pass
	addressOnlyAltToldMu           sync.Mutex                            // Guards addressOnlyAltTold
	ignoreSuspensionsOfAltAccounts bool                                  // Ignore suspensions of alt accounts (own suspensions are always enforced)

	isAmbassadorMatch *atomic.Bool // True if the player is ambassadoring in the current match

	// sentSNSParty is set once the session's client sends any SNS party request (markSNSPartyClient).
	// A client that speaks the game's SNS party messages handles their notifies too, whatever social
	// level it declared at login, so ReadsPartyData counts it as a reader.
	sentSNSParty *atomic.Bool

	currentPartyID    uuid.UUID // current party (SNS or group) — Nakama party UUID the session is currently in
	currentSNSPartyID uint64    // SNS wire party ID

	sessionDurationOnce sync.Once // Ensures the session-duration metrics goroutine is spawned exactly once
	snsPartyCloseOnce   sync.Once // Ensures the SNS party leave-on-close goroutine is spawned exactly once

	// MatchLifecycle tracks this player's position in the match participation
	// lifecycle (observer mode only — logs transitions, does not gate behavior).
	MatchLifecycle *PlayerMatchLifecycle
}

func (s *SessionParameters) UserID() string {
	if s == nil || s.profile == nil {
		return ""
	}
	return s.profile.UserID()
}

func (s *SessionParameters) DisplayName(groupID string) string {
	if s == nil || s.profile == nil {
		return ""
	}
	if s.userDisplayNameOverride != "" {
		return s.userDisplayNameOverride
	}
	return s.profile.GetGroupIGN(groupID)
}

func (s *SessionParameters) IsIGPOpen() bool {
	if s.isIGPOpen == nil {
		return false
	}
	return s.isIGPOpen.Load()
}

// MetricsTags is the shared tag source for every login-path metric that does not
// carry the full SystemInfo tuple (login_process_latency, session_duration_seconds,
// session_authenticate/authorize/initialize) as well as the base for login_success.
// SEC-4: device_type and build_version are attacker-controlled (both derive from the
// login payload) and MUST be bounded here at the source, or a randomized payload
// mints unbounded Prometheus series on every one of those metrics. device_type shares
// its source (SystemInfo.HeadsetType) with the bounded headset_type tag, so it is
// bounded identically; build_version shares its source (BuildNumber) with build_number.
func (s *SessionParameters) MetricsTags() map[string]string {
	return map[string]string{
		"websocket_auth": fmt.Sprintf("%t", s.IsWebsocketAuthenticated),
		"is_vr":          fmt.Sprintf("%t", s.IsVR()),
		"is_pcvr":        fmt.Sprintf("%t", s.IsPCVR()),
		"build_version":  boundBuildNumberTag(s.BuildNumber()),
		"device_type":    s.boundDeviceType(),
		"error":          "",
		"device_linked":  "",
	}
}

// boundDeviceType returns the SEC-4-bounded headset tag for metrics. It mirrors
// DeviceType() but buckets any non-canonical headset to metricTagOther via
// boundHeadsetMetricTag (DeviceType()/normalizeHeadsetType alone fall through to the
// raw client string). Kept separate from DeviceType() so the latter still reports the
// real device type to any non-metrics caller.
func (s *SessionParameters) boundDeviceType() string {
	if s.loginPayload == nil {
		return boundHeadsetMetricTag("")
	}
	return boundHeadsetMetricTag(s.loginPayload.SystemInfo.HeadsetType)
}

// SocialLevel is the social message level the session's client declared at login (0: none, the stock
// game or a runtime without social support). EVR-Runtime and nevr-runtime clients both declare one.
func (s *SessionParameters) SocialLevel() int {
	return s.loginPayload.SocialLevel()
}

// ReadsPartyData is whether the session's client reads SNS party data (SNSPartyDataNotify), which is
// what moves a party member to the leader's lobby in game (FollowParty). A runtime client says so at
// login (social level 1 or more). A stock client declares nothing, and is counted as a reader once it
// has sent an SNS party request: the party it is in was made with the game's own SNS party messages,
// so the game's handlers for that party's notifies are live.
func (s *SessionParameters) ReadsPartyData() bool {
	if s == nil {
		return false
	}
	return s.SocialLevel() >= 1 || (s.sentSNSParty != nil && s.sentSNSParty.Load())
}

// markSNSPartyClient records that the session's client sent an SNS party request. It reports whether
// this was the first one.
func (s *SessionParameters) markSNSPartyClient() bool {
	if s == nil || s.sentSNSParty == nil {
		return false
	}
	return !s.sentSNSParty.Swap(true)
}

// RuntimeKind is the runtime the session's client declared at login: evr.RuntimeKindEVR,
// evr.RuntimeKindNEVR, or evr.RuntimeKindNone for the stock game.
func (s *SessionParameters) RuntimeKind() string {
	if s == nil {
		return evr.RuntimeKindNone
	}
	return s.loginPayload.RuntimeKind()
}

// RuntimeBuild is the runtime build the game client declared at login: its `git describe`
// (evr_runtime.build or nevr_identity.build), "" if it declared none.
func (s *SessionParameters) RuntimeBuild() string {
	if s == nil {
		return ""
	}
	return s.loginPayload.RuntimeBuild()
}

// RuntimeVersion is the runtime version the game client declared at login (evr_runtime.version or
// nevr_identity.version), "" if it declared none.
func (s *SessionParameters) RuntimeVersion() string {
	if s == nil {
		return ""
	}
	return s.loginPayload.RuntimeVersion()
}

// NevrRuntimeBuild is RuntimeBuild under its earlier name.
func (s *SessionParameters) NevrRuntimeBuild() string { return s.RuntimeBuild() }

// NevrRuntimeVersion is RuntimeVersion under its earlier name.
func (s *SessionParameters) NevrRuntimeVersion() string { return s.RuntimeVersion() }

// RuntimePlatform is the platform an EVR-Runtime client declared at login ("pc" or "quest"), "" for a
// nevr-runtime or stock client.
func (s *SessionParameters) RuntimePlatform() string {
	if s == nil || s.loginPayload == nil || s.loginPayload.Runtime == nil {
		return ""
	}
	return s.loginPayload.Runtime.Platform
}

// RuntimeChannel is the update channel an EVR-Runtime client declared at login ("stable" or "beta"), "" for a
// nevr-runtime or stock client.
func (s *SessionParameters) RuntimeChannel() string {
	if s == nil || s.loginPayload == nil || s.loginPayload.Runtime == nil {
		return ""
	}
	return s.loginPayload.Runtime.Channel
}

// Plugins is the plugin report the session's client declared at login, as decoded (empty for a stock
// client).
func (s *SessionParameters) Plugins() []evr.EVRRuntimePlugin {
	if s == nil {
		return nil
	}
	return s.loginPayload.RuntimePlugins()
}

// PluginsLoaded names each plugin the client's loader loaded, "name@ver".
func (s *SessionParameters) PluginsLoaded() []string {
	loaded := []string{}
	for _, p := range s.Plugins() {
		if !p.Loaded {
			continue
		}
		if p.Version != "" {
			loaded = append(loaded, p.Name+"@"+p.Version)
		} else {
			loaded = append(loaded, p.Name)
		}
	}
	return loaded
}

// PluginsFailed names each plugin the client enabled and could not load, "name: reason"; a required
// plugin is marked.
func (s *SessionParameters) PluginsFailed() []string {
	failed := []string{}
	for _, p := range s.Plugins() {
		if !p.Enabled || p.Loaded {
			continue
		}
		name := p.Name
		if p.Required {
			name += " (required)"
		}
		reason := p.Error
		if reason == "" {
			reason = "(no reason given)"
		}
		failed = append(failed, name+": "+reason)
	}
	return failed
}

// loginClientLogFields are the fields of the "Login client" line: which runtime the client declared
// (EVR-Runtime, nevr-runtime or none), its version, build, platform and social level, and what its plugin loader
// did. The build and social fields keep their nevr_ names so existing log queries still match.
func loginClientLogFields(s *SessionParameters) []zap.Field {
	return []zap.Field{
		zap.String("runtime", s.RuntimeKind()),
		zap.String("runtime_version", s.RuntimeVersion()),
		zap.String("runtime_channel", s.RuntimeChannel()),
		zap.String("runtime_platform", s.RuntimePlatform()),
		zap.String("nevr_runtime_build", s.RuntimeBuild()),
		zap.Int("nevr_social", s.SocialLevel()),
		zap.Int("plugins_configured", len(s.Plugins())),
		zap.Strings("plugins_loaded", s.PluginsLoaded()),
		zap.Strings("plugins_failed", s.PluginsFailed()),
	}
}

func (s *SessionParameters) IsVR() bool {
	if s.loginPayload == nil {
		return false
	}
	return s.loginPayload.SystemInfo.HeadsetType != "No VR"
}

func (s *SessionParameters) IsPCVR() bool {
	if s.loginPayload == nil {
		return false
	}
	return s.loginPayload.BuildNumber != evr.StandaloneBuildNumber
}

func (s *SessionParameters) BuildNumber() evr.BuildNumber {
	if s.loginPayload == nil {
		return 0
	}
	return s.loginPayload.BuildNumber
}

func (s *SessionParameters) DeviceType() string {
	if s.loginPayload == nil {
		return "Unknown"
	}
	return normalizeHeadsetType(s.loginPayload.SystemInfo.HeadsetType)
}

func (s *SessionParameters) DiscordID() string {
	if s.profile == nil {
		return ""
	}
	return s.profile.DiscordID()
}

func (s *SessionParameters) GeoHash() string {
	if s.ipInfo == nil {
		return ""
	}
	return s.ipInfo.GeoHash(2)
}

// getMatchLifecycle returns the PlayerMatchLifecycle for the given session.
// Returns nil if session parameters are unavailable.
func getMatchLifecycle(session *sessionWS) *PlayerMatchLifecycle {
	params, ok := LoadParams(session.Context())
	if !ok || params == nil {
		return nil
	}
	return params.MatchLifecycle
}

func StoreParams(ctx context.Context, params *SessionParameters) {
	if ptr, ok := ctx.Value(ctxSessionParametersKey{}).(*atomic.Pointer[SessionParameters]); ok && ptr != nil {
		ptr.Store(params)
	}
}

func LoadParams(ctx context.Context) (parameters *SessionParameters, found bool) {
	if ctx == nil {
		return nil, false
	}
	params, ok := ctx.Value(ctxSessionParametersKey{}).(*atomic.Pointer[SessionParameters])
	if !ok {
		return nil, false
	}
	p := params.Load()
	if p == nil {
		return nil, false
	}
	return p, true
}
