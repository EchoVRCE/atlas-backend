package evr

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"reflect"
	"unicode/utf8"

	"github.com/gofrs/uuid/v5"
)

type BuildNumber int64

const (
	StandaloneBuildNumber BuildNumber = 630783
	PCVRBuild             BuildNumber = 631547
)

var KnownBuilds = []BuildNumber{
	StandaloneBuildNumber,
	PCVRBuild,
}

// LoginRequest represents a message from client to server requesting for a user sign-in.
type LoginRequest struct {
	PreviousSessionID uuid.UUID // This is the old session id, if it had one.
	XPID              EvrId
	Payload           LoginProfile
}

func (lr LoginRequest) String() string {
	return fmt.Sprintf("%T(Session=%s, XPID=%s, HMDSerialNumber=%s, HeadsetType=%s)", lr, lr.PreviousSessionID, lr.XPID, lr.Payload.HMDSerialNumber, lr.Payload.SystemInfo.HeadsetType)
}

func (m *LoginRequest) Stream(s *EasyStream) error {
	return RunErrorFunctions([]func() error{
		func() error { return s.StreamGUID(&m.PreviousSessionID) },
		func() error { return s.StreamNumber(binary.LittleEndian, &m.XPID.PlatformCode) },
		func() error { return s.StreamNumber(binary.LittleEndian, &m.XPID.AccountId) },
		func() error { return s.StreamJson(&m.Payload, true, NoCompression) },
	})
}

func NewLoginRequest(session uuid.UUID, userId EvrId, loginData LoginProfile) (*LoginRequest, error) {
	return &LoginRequest{
		PreviousSessionID: session,
		XPID:              userId,
		Payload:           loginData,
	}, nil
}

func (m *LoginRequest) GetEvrID() EvrId {
	return m.XPID
}

type LoginProfile struct {
	AccountId                   uint64      `json:"accountid"`
	DisplayName                 string      `json:"displayname"`
	BypassAuth                  bool        `json:"bypassauth"`
	AccessToken                 string      `json:"access_token"`
	Nonce                       string      `json:"nonce"`
	BuildNumber                 BuildNumber `json:"buildversion"`
	LobbyVersion                uint64      `json:"lobbyversion"`
	AppId                       uint64      `json:"appid"`
	PublisherLock               string      `json:"publisher_lock"`
	HMDSerialNumber             string      `json:"hmdserialnumber"`
	DesiredClientProfileVersion int64       `json:"desiredclientprofileversion"`
	SystemInfo                  SystemInfo  `json:"system_info"`
	// A client declares the runtime it runs on, if any, in one of two ways, and the stock game in neither:
	//   - Runtime: an EVR-Runtime client (PC or Quest), its "evr_runtime" object.
	//   - NevrIdentity, NevrSocial, NevrPlugins: a nevr-runtime client, still supported.
	// The social level is the social message level the client understands: the server sends a newer
	// social message (tablet parties, friend presence, recently met) only to a session that declared it.
	Runtime      *EVRRuntime   `json:"evr_runtime,omitempty"`
	NevrIdentity *NevrIdentity `json:"nevr_identity,omitempty"`
	NevrSocial   int           `json:"nevr_social,omitempty"`
	NevrPlugins  NevrPlugins   `json:"nevr_plugins,omitempty"`
}

// Runtime kinds (LoginProfile.RuntimeKind).
const (
	RuntimeKindNone = ""     // the stock game
	RuntimeKindEVR  = "evr"  // EVR-Runtime
	RuntimeKindNEVR = "nevr" // nevr-runtime
)

// The plugin report is client input that is logged: at most MaxRuntimePlugins entries, each text at most
// MaxRuntimePluginText bytes.
const (
	MaxRuntimePlugins    = 64
	MaxRuntimePluginText = 128
)

// EVR-Runtime platforms (EVRRuntime.Platform).
const (
	RuntimePlatformPC    = "pc"
	RuntimePlatformQuest = "quest"
)

// EVRRuntime is the EVR-Runtime build a client declares at login, in its "evr_runtime" object:
//
//	{"version":"0.2.0","build":"v0.2.0-3-gabc","commit":"abc","platform":"quest","channel":"stable",
//	 "social":1,"plugins":[{"name":"party","file":"libevr_party.so","enabled":true,"loaded":true,"ver":"0.2.0"}]}
type EVRRuntime struct {
	Version  string `json:"version"`  // release version, "0.2.0" (a leading "v" is allowed)
	Build    string `json:"build"`    // git describe of the build
	Commit   string `json:"commit"`   // commit it was built from
	Platform string `json:"platform"` // RuntimePlatformPC or RuntimePlatformQuest
	Channel  string `json:"channel"`  // update channel, "stable" or "beta"
	Social   int    `json:"social"`   // social message level, 0 for none
	// LoginKey is the SHA-256 (hex) of a secret the client made for this run. Who shows the secret itself is the game that
	// logged in, and gets a token for its player (/evr/runtime/token). The hash gives nobody anything.
	LoginKey string            `json:"login_key,omitempty"`
	Plugins  EVRRuntimePlugins `json:"plugins,omitempty"`
}

// EVRRuntimePlugins is the plugin report of a login. It decodes whatever the client sent without ever
// failing the login payload it sits in: a value that is not an array is an empty report, an entry of the
// wrong shape is dropped and the others are kept, at most MaxRuntimePlugins entries are kept, and each
// text is cut to MaxRuntimePluginText bytes at a rune boundary (it is logged).
type EVRRuntimePlugins []EVRRuntimePlugin

func (l *EVRRuntimePlugins) UnmarshalJSON(data []byte) error {
	*l = nil
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil // not an array (or null): an empty report
	}
	for _, entry := range raw {
		if len(*l) >= MaxRuntimePlugins {
			break
		}
		var plugin EVRRuntimePlugin
		if err := json.Unmarshal(entry, &plugin); err != nil {
			continue
		}
		plugin.Name = cutText(plugin.Name, MaxRuntimePluginText)
		plugin.File = cutText(plugin.File, MaxRuntimePluginText)
		plugin.Error = cutText(plugin.Error, MaxRuntimePluginText)
		plugin.Version = cutText(plugin.Version, MaxRuntimePluginText)
		*l = append(*l, plugin)
	}
	return nil
}

// cutText returns s cut to at most max bytes, never in the middle of a rune.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// EVRRuntimePlugin is one entry of the plugin report: what the runtime's loader did with one configured
// plugin. Error is set for an enabled plugin that did not load; Version, API and Caps for one that did.
type EVRRuntimePlugin struct {
	Name     string `json:"name"`
	File     string `json:"file"`
	Enabled  bool   `json:"enabled"`
	Required bool   `json:"required"`
	Loaded   bool   `json:"loaded"`
	Error    string `json:"error,omitempty"`
	Version  string `json:"ver,omitempty"`
	API      uint32 `json:"api,omitempty"`
	Caps     uint32 `json:"caps,omitempty"`
}

// NevrPlugins is a nevr-runtime client's plugin report ("nevr_plugins"). It is the same report as
// EVRRuntimePlugins and is decoded the same tolerant, bounded way.
type NevrPlugins = EVRRuntimePlugins

// NevrPlugin is one entry of a nevr-runtime client's plugin report.
type NevrPlugin = EVRRuntimePlugin

// The bounds of a plugin report, under their nevr-runtime names.
const (
	MaxNevrPlugins    = MaxRuntimePlugins
	MaxNevrPluginText = MaxRuntimePluginText
)

// NevrIdentity is the nevr-runtime build a client declares at login ("nevr_identity").
type NevrIdentity struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Build     string `json:"build"`
	BuildType string `json:"build_type"`
}

// RuntimeKind is the runtime the client declared: RuntimeKindEVR, RuntimeKindNEVR, or RuntimeKindNone for
// the stock game. A login that declares both is taken as EVR-Runtime.
func (ld *LoginProfile) RuntimeKind() string {
	switch {
	case ld == nil:
		return RuntimeKindNone
	case ld.Runtime != nil:
		return RuntimeKindEVR
	case ld.NevrIdentity != nil || ld.NevrSocial != 0 || len(ld.NevrPlugins) != 0:
		return RuntimeKindNEVR
	}
	return RuntimeKindNone
}

// RuntimeVersion is the declared runtime's release version, "" for the stock game.
func (ld *LoginProfile) RuntimeVersion() string {
	switch ld.RuntimeKind() {
	case RuntimeKindEVR:
		return ld.Runtime.Version
	case RuntimeKindNEVR:
		if ld.NevrIdentity != nil {
			return ld.NevrIdentity.Version
		}
	}
	return ""
}

// RuntimeBuild is the declared runtime's `git describe`, "" for the stock game.
func (ld *LoginProfile) RuntimeBuild() string {
	switch ld.RuntimeKind() {
	case RuntimeKindEVR:
		return ld.Runtime.Build
	case RuntimeKindNEVR:
		if ld.NevrIdentity != nil {
			return ld.NevrIdentity.Build
		}
	}
	return ""
}

// RuntimePlugins is the declared runtime's plugin report, nil for the stock game.
func (ld *LoginProfile) RuntimePlugins() []EVRRuntimePlugin {
	switch ld.RuntimeKind() {
	case RuntimeKindEVR:
		return ld.Runtime.Plugins
	case RuntimeKindNEVR:
		return ld.NevrPlugins
	}
	return nil
}

// IsEmpty reports whether nothing at all was declared: the payload is the zero LoginProfile.
func (ld *LoginProfile) IsEmpty() bool {
	return ld == nil || reflect.ValueOf(*ld).IsZero()
}

// SocialLevel is the social message level the client declared, 0 for a client that declared none.
func (ld *LoginProfile) SocialLevel() int {
	switch ld.RuntimeKind() {
	case RuntimeKindEVR:
		return ld.Runtime.Social
	case RuntimeKindNEVR:
		return ld.NevrSocial
	}
	return 0
}

func (ld *LoginProfile) String() string {
	return fmt.Sprintf("%s(account_id=%d, display_name=%s, hmd_serial_number=%s, "+
		")", "LoginData", ld.AccountId, ld.DisplayName, ld.HMDSerialNumber)
}

type GraphicsSettings struct {
	TemporalAA                        bool    `json:"temporalaa"`
	Fullscreen                        bool    `json:"fullscreen"`
	Display                           int64   `json:"display"`
	ResolutionScale                   float32 `json:"resolutionscale"`
	AdaptiveResolutionTargetFramerate int64   `json:"adaptiverestargetframerate"`
	AdaptiveResolutionMaxScale        float32 `json:"adaptiveresmaxscale"`
	AdaptiveResolution                bool    `json:"adaptiveresolution"`
	AdaptiveResolutionMinScale        float32 `json:"adaptiveresminscale"`
	AdaptiveResolutionHeadroom        float32 `json:"adaptiveresheadroom"`
	QualityLevel                      int64   `json:"qualitylevel"`
	Quality                           Quality `json:"quality"`
	MSAA                              int64   `json:"msaa"`
	Sharpening                        float32 `json:"sharpening"`
	MultiResolution                   bool    `json:"multires"`
	Gamma                             float32 `json:"gamma"`
	CaptureFOV                        float32 `json:"capturefov"`
}

type Quality struct {
	ShadowResolution   int64   `json:"shadowresolution"`
	FX                 int64   `json:"fx"`
	Bloom              bool    `json:"bloom"`
	CascadeResolution  int64   `json:"cascaderesolution"`
	CascadeDistance    float32 `json:"cascadedistance"`
	Textures           int64   `json:"textures"`
	ShadowMSAA         int64   `json:"shadowmsaa"`
	Meshes             int64   `json:"meshes"`
	ShadowFilterScale  float32 `json:"shadowfilterscale"`
	StaggerFarCascades bool    `json:"staggerfarcascades"`
	Volumetrics        bool    `json:"volumetrics"`
	Lights             int64   `json:"lights"`
	Shadows            int64   `json:"shadows"`
	Anims              int64   `json:"anims"`
}

type SystemInfo struct {
	HeadsetType        string `json:"headset_type"`
	DriverVersion      string `json:"driver_version"`
	NetworkType        string `json:"network_type"`
	VideoCard          string `json:"video_card"`
	CPUModel           string `json:"cpu"`
	NumPhysicalCores   int64  `json:"num_physical_cores"`
	NumLogicalCores    int64  `json:"num_logical_cores"`
	MemoryTotal        int64  `json:"memory_total"`
	MemoryUsed         int64  `json:"memory_used"`
	DedicatedGPUMemory int64  `json:"dedicated_gpu_memory"`
}
