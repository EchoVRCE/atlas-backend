package evr

import (
	"encoding/json"
	"testing"
)

// The three kinds of client atlas serves: EVR-Runtime (its "evr_runtime" object), nevr-runtime (its
// nevr_* fields) and the stock game (neither).
func TestLoginProfileRuntimeKinds(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		kind     string
		version  string
		build    string
		social   int
		plugins  int
		platform string
	}{
		{
			name: "EVR-Runtime on Quest",
			raw: `{"accountid":7,"buildversion":631547,"evr_runtime":{"version":"0.2.0","build":"v0.2.0-3-gabc",
				"commit":"abc","platform":"quest","channel":"beta","social":1,
				"plugins":[{"name":"party","file":"libevr_party.so","enabled":true,"loaded":true,"ver":"0.2.0"}]}}`,
			kind: RuntimeKindEVR, version: "0.2.0", build: "v0.2.0-3-gabc", social: 1, plugins: 1, platform: RuntimePlatformQuest,
		},
		{
			name: "nevr-runtime",
			raw: `{"accountid":7,"buildversion":631547,
				"nevr_identity":{"version":"4.2.0","commit":"abc","build":"v4.2.0-5-gabc","build_type":"Release"},
				"nevr_social":1,"nevr_plugins":[{"name":"x","enabled":true,"loaded":true}]}`,
			kind: RuntimeKindNEVR, version: "4.2.0", build: "v4.2.0-5-gabc", social: 1, plugins: 1,
		},
		{
			name: "nevr-runtime that declares only its social level",
			raw:  `{"accountid":7,"nevr_social":1}`,
			kind: RuntimeKindNEVR, social: 1,
		},
		{
			name: "stock game",
			raw:  `{"accountid":7,"buildversion":631547}`,
			kind: RuntimeKindNone,
		},
		{
			name: "both declared: EVR-Runtime wins",
			raw: `{"accountid":7,"evr_runtime":{"version":"0.2.0","social":0},
				"nevr_identity":{"version":"4.2.0"},"nevr_social":1}`,
			kind: RuntimeKindEVR, version: "0.2.0", social: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var p LoginProfile
			if err := json.Unmarshal([]byte(c.raw), &p); err != nil {
				t.Fatal(err)
			}
			if got := p.RuntimeKind(); got != c.kind {
				t.Fatalf("RuntimeKind = %q, want %q", got, c.kind)
			}
			if got := p.RuntimeVersion(); got != c.version {
				t.Fatalf("RuntimeVersion = %q, want %q", got, c.version)
			}
			if got := p.RuntimeBuild(); got != c.build {
				t.Fatalf("RuntimeBuild = %q, want %q", got, c.build)
			}
			if got := p.SocialLevel(); got != c.social {
				t.Fatalf("SocialLevel = %d, want %d", got, c.social)
			}
			if got := len(p.RuntimePlugins()); got != c.plugins {
				t.Fatalf("got %d plugins, want %d", got, c.plugins)
			}
			platform := ""
			if p.Runtime != nil {
				platform = p.Runtime.Platform
			}
			if platform != c.platform {
				t.Fatalf("platform = %q, want %q", platform, c.platform)
			}
		})
	}

	var none *LoginProfile
	if none.RuntimeKind() != RuntimeKindNone || none.SocialLevel() != 0 || none.RuntimeVersion() != "" {
		t.Fatal("a nil profile declares nothing")
	}
}

// An EVR-Runtime plugin report is decoded with the same bounds as a nevr-runtime one.
func TestEVRRuntimePluginReportIsTolerant(t *testing.T) {
	var p LoginProfile
	raw := `{"accountid":7,"evr_runtime":{"version":"0.2.0","plugins":"nope"}}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("a bad plugin report failed the login payload: %v", err)
	}
	if p.Runtime == nil || p.Runtime.Version != "0.2.0" || len(p.Runtime.Plugins) != 0 {
		t.Fatalf("read wrong: %+v", p.Runtime)
	}
}
