package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// The game asks for its configs on a connection that never logs in: the lobby poster follows the logins from its address.
func TestConfigLobbyPosterFollowsTheLogin(t *testing.T) {
	const home, away = "192.0.2.1", "192.0.2.2"
	evrLogin := &evr.LoginProfile{Runtime: &evr.EVRRuntime{Version: "0.11.16"}}
	stock := &evr.LoginProfile{}
	type login struct {
		ip      string
		profile *evr.LoginProfile // nil: the login has not succeeded
	}
	for name, c := range map[string]struct {
		logins []login
		want   string
	}{
		"nobody logged in":            {nil, configNewsTexture},
		"evr runtime":                 {[]login{{home, evrLogin}}, configRuntimeLobbyTexture},
		"two with evr runtime":        {[]login{{home, evrLogin}, {home, evrLogin}}, configRuntimeLobbyTexture},
		"stock game":                  {[]login{{home, stock}}, configNewsTexture},
		"both in one house":           {[]login{{home, evrLogin}, {home, stock}}, configNewsTexture},
		"evr runtime somewhere else":  {[]login{{away, evrLogin}}, configNewsTexture},
		"stock game somewhere else":   {[]login{{home, evrLogin}, {away, stock}}, configRuntimeLobbyTexture},
		"a login that is not through": {[]login{{home, nil}}, configNewsTexture},
	} {
		t.Run(name, func(t *testing.T) {
			installConfigStub(t, &configTestStub{})
			registry := &LocalSessionRegistry{sessions: &MapOf[uuid.UUID, Session]{}}
			p := &EvrPipeline{sessionRegistry: registry}
			for _, l := range c.logins {
				s, _ := newNilIdentityConfigSession(t, p)
				s.clientIP, s.format = l.ip, SessionFormatEVR
				params := &SessionParameters{loginKey: &atomic.Pointer[evr.LoginProfile]{}}
				params.loginKey.Store(l.profile)
				ptr := &atomic.Pointer[SessionParameters]{}
				ptr.Store(params)
				s.ctx = context.WithValue(s.ctx, ctxSessionParametersKey{}, ptr)
				registry.sessions.Store(s.id, s)
			}
			asking, sent := newNilIdentityConfigSession(t, p)
			asking.clientIP, asking.format = home, SessionFormatEVR
			registry.sessions.Store(asking.id, asking)

			require.NoError(t, p.configRequest(asking.ctx, asking.logger, asking, &evr.ConfigRequest{Type: configBattlePassType, ID: configBattlePassType}))
			require.NotEmpty(t, *sent)
			reply, err := json.Marshal((*sent)[0])
			require.NoError(t, err)
			require.Contains(t, string(reply), c.want)
			if c.want == configNewsTexture {
				require.NotContains(t, string(reply), configRuntimeLobbyTexture)
			}
		})
	}
}
