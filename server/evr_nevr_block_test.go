package server

import (
	"encoding/json"
	"net"
	"testing"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"
)

// noLoginSession is what nevr-runtime writes for a server that has no login session (server/guid_text.h).
const noLoginSession = "00000000-0000-0000-0000-000000000000"

// nevrRuntimeRegistrationFrame is the registration of a nevr-runtime game server (v6.18.1,
// src/runtime/server/registration_envelope.cpp, BuildRegistrationEnvelope).
func nevrRuntimeRegistrationFrame(loginSessionID string, serverID uint64, ip net.IP, port uint16) []byte {
	f := &registrationFields{}
	f.text(1, loginSessionID).number(2, serverID).text(3, ip.String()).number(4, uint64(port)).
		number(5, uint64(evr.DefaultRegion)).number(6, wireVersionLock).number(7, 8333).text(8, "v6.18.1").
		packedFixed64(9, uint64(evr.ToSymbol("mpl_arena_a"))).text(10, "default").text(11, "any").text(13, "echocombat")
	return f.frame("")
}

// nevrServerRSRegistrationFrame is the registration of nevr-server-rs (1.0.0, nevr-server/src/fleet.rs,
// build_registration_message).
func nevrServerRSRegistrationFrame(serverID uint64, ip net.IP, port uint16) []byte {
	f := &registrationFields{}
	f.number(2, serverID).text(3, ip.String()).number(4, uint64(port)).number(7, 8333).text(8, "1.0.0")
	return f.frame(uuid.Must(uuid.NewV4()).String())
}

// Which servers the rule takes for nevr, from the bytes each one sends.
func TestNEVRGameServerFamily(t *testing.T) {
	ip := net.IPv4(192, 168, 1, 5)
	arena := evr.ToSymbol("mpl_arena_a")
	tests := []struct {
		name  string
		frame []byte
		want  string
	}{
		{"nevr-runtime with a login session", nevrRuntimeRegistrationFrame("11111111-2222-3333-4444-555555555555", 7, ip, 6792), NEVRGameServerRuntime},
		{"nevr-runtime without a login session", nevrRuntimeRegistrationFrame(noLoginSession, 7, ip, 6792), NEVRGameServerRuntime},
		{"nevr-server-rs", nevrServerRSRegistrationFrame(7, ip, 6792), NEVRGameServerRust},
		{"legacy native server, and Echo-RS's first registration", legacyRegistrationFrame(7, ip, 6792), ""},
		{"Echo-RS with its levels", echoRSRegistrationFrame(7, ip, 6792, arena), ""},
		{"Echo-RS, if it came to send its version with its version lock", func() []byte {
			f := &registrationFields{}
			return f.number(2, 7).number(6, wireVersionLock).text(8, "0.9.0").frame("")
		}(), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, nevrGameServerFamily(registrationInFrame(t, tc.frame)))
		})
	}
	require.Empty(t, nevrGameServerFamily(nil))
}

// registrationInFrame is the registration the handler is given for a frame: the protobuf one as it came, the legacy one
// in the envelope that ProcessRequestEVR makes of it.
func registrationInFrame(t *testing.T, frame []byte) *rtapi.GameServerRegistrationMessage {
	t.Helper()
	msgs, err := evr.ParsePacket(frame)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	switch m := msgs[0].(type) {
	case *evr.NEVRProtobufMessageV1:
		env := &rtapi.Envelope{}
		require.NoError(t, proto.Unmarshal(m.Payload, env))
		require.NotNil(t, env.GetGameServerRegistration(), "not a registration")
		require.Equal(t, uint64(7), env.GetGameServerRegistration().ServerId, "the field numbers differ from the ones here")
		return env.GetGameServerRegistration()
	case *evr.BroadcasterRegistrationRequest:
		require.Equal(t, uint64(7), m.ServerID)
		require.Equal(t, uint16(6792), m.Port)
		require.Equal(t, "192.168.1.5", m.InternalIP.String())
		require.Equal(t, evr.Symbol(wireVersionLock), m.VersionLock)
		return &rtapi.GameServerRegistrationMessage{ServerId: m.ServerID, InternalIpAddress: m.InternalIP.String(),
			Port: uint32(m.Port), Region: uint64(m.Region), VersionLock: uint64(m.VersionLock)}
	default:
		t.Fatalf("not a registration: %T", m)
		return nil
	}
}

// With the settings a fresh service has, a nevr game server is refused: it gets the reason and the Restricted code, the
// socket is closed, it is listed nowhere, and the refusal is counted and logged.
func TestNEVRGameServersAreRefusedByDefault(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	rig := newRegistrationRig(t, zap.New(core))
	ip := net.IPv4(192, 168, 1, 5)

	tests := []struct {
		name    string
		family  string
		version string
		frame   []byte
	}{
		{"nevr-runtime with a login session", NEVRGameServerRuntime, "v6.18.1", nevrRuntimeRegistrationFrame(uuid.Must(uuid.NewV4()).String(), 7, ip, rig.port)},
		{"nevr-runtime without a login session", NEVRGameServerRuntime, "v6.18.1", nevrRuntimeRegistrationFrame(noLoginSession, 7, ip, rig.port)},
		{"nevr-server-rs", NEVRGameServerRust, "1.0.0", nevrServerRSRegistrationFrame(7, ip, rig.port)},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := rig.register(t, "", tc.frame)
			require.True(t, a.closed, "a refused server's socket stays open")
			require.Nil(t, a.success)
			require.Nil(t, a.legacySuccess)
			require.NotNil(t, a.err, "the host never got the reason")
			require.Equal(t, int32(rtapi.Error_CODE_REGISTRATION_FAILED), a.err.Code)
			require.Equal(t, tc.family+" game servers are not accepted by this service", a.err.Message)
			require.Equal(t, []byte{byte(evr.BroadcasterRegistration_Restricted)}, a.legacyFailure, "the host never got the failure code")
			require.Nil(t, rig.presence(t, 7), "a refused server is listed in the guild")

			require.Equal(t, int64(i+1), rig.metrics.count("gameserver_registration_refused"))
			require.Equal(t, map[string]string{"reason": "nevr", "server_family": tc.family}, rig.metrics.tagsFor("gameserver_registration_refused"))
			lines := logs.TakeAll()
			require.Len(t, lines, 1, "one line for one refusal")
			require.Equal(t, "Refused nevr game server", lines[0].Message)
			fields := lines[0].ContextMap()
			require.Equal(t, tc.family, fields["server_family"])
			require.Equal(t, tc.version, fields["server_version"])
			require.Equal(t, rig.host.String(), fields["operator_id"])
			require.Equal(t, "127.0.0.1", fields["client_ip"])
		})
	}

	// The answer is written before the close, never lost to it.
	for range 25 {
		a := rig.register(t, "", tests[0].frame)
		require.NotNil(t, a.err)
		require.NotNil(t, a.legacyFailure)
		require.True(t, a.closed)
	}
}

// With refuse_nevr_game_servers false, nevr game servers register as they did before the setting.
func TestNEVRGameServersRegisterWhenTheSettingAllowsThem(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RefuseNEVRGameServers: new(bool)})
	rig := newRegistrationRig(t, zap.NewNop())
	ip := net.IPv4(192, 168, 1, 5)

	t.Run("servers", func(t *testing.T) {
		for id, frame := range map[uint64][]byte{
			7: nevrRuntimeRegistrationFrame(noLoginSession, 7, ip, rig.port),
			8: nevrServerRSRegistrationFrame(8, ip, rig.port),
		} {
			t.Run(nevrGameServerFamilyOfFrame(t, frame), func(t *testing.T) {
				t.Parallel()
				a := rig.register(t, "", frame)
				require.Nil(t, a.err)
				require.False(t, a.closed)
				require.Equal(t, id, a.success.ServerId)
				require.NotNil(t, rig.presence(t, id))
			})
		}
	})
	require.Zero(t, rig.metrics.count("gameserver_registration_refused"))
}

func nevrGameServerFamilyOfFrame(t *testing.T, frame []byte) string {
	t.Helper()
	msgs, err := evr.ParsePacket(frame)
	require.NoError(t, err)
	env := &rtapi.Envelope{}
	require.NoError(t, proto.Unmarshal(msgs[0].(*evr.NEVRProtobufMessageV1).Payload, env))
	return nevrGameServerFamily(env.GetGameServerRegistration())
}

// Only an explicit false in the stored settings accepts nevr game servers: a record from before the setting refuses, and
// so does what a first load writes back for it.
func TestRefusesNEVRGameServersByDefault(t *testing.T) {
	for stored, want := range map[string]bool{
		`{}`:                                    true,
		`{"refuse_nevr_game_servers":null}`:     true,
		`{"refuse_nevr_game_servers":true}`:     true,
		`{"refuse_nevr_game_servers":false}`:    false,
		(&ServiceSettingsData{}).String():       true,
		`{"disable_login_message":"back soon"}`: true,
	} {
		s := &ServiceSettingsData{}
		require.NoError(t, json.Unmarshal([]byte(stored), s))
		require.Equal(t, want, s.RefusesNEVRGameServers(), stored)
	}
}
