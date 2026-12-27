package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// These tests play a game server's side of its registration against the real websocket acceptor: the bytes each kind of
// server sends, written field by field from that server's own source, over a real socket, up to the answer it gets.

const (
	frameLegacyRegistration = 0x7777777777777777 // ERGameServerRegistrationRequest
	frameProtobufEnvelope   = 0x9ee5107d9e29fd63 // the protobuf Envelope, binary
	wireVersionLock         = 0xC62F01D78F77910D // the lock of the last game version, which every server here names
)

// evrFrame is a message as every game server frames it: marker, symbol, payload length, payload.
func evrFrame(symbol uint64, payload []byte) []byte {
	b := append([]byte{}, evr.MessageMarker...)
	b = binary.LittleEndian.AppendUint64(b, symbol)
	b = binary.LittleEndian.AppendUint64(b, uint64(len(payload)))
	return append(b, payload...)
}

// legacyRegistrationFrame is the 40-byte registration that EchoRelay's pnsradgameserver.dll sends
// (EchoRelay.GameServer/messages.h, ERLobbyRegistrationRequest) and that Echo-RS copies (v0.8.3, src/upstream.rs,
// to_echorelay): server id, IPv4 address, port, ten bytes of padding, region, version lock.
func legacyRegistrationFrame(serverID uint64, internalIP net.IP, port uint16) []byte {
	p := binary.LittleEndian.AppendUint64(nil, serverID)
	p = append(p, internalIP.To4()...)
	p = binary.LittleEndian.AppendUint16(p, port)
	p = append(p, make([]byte, 10)...)
	p = binary.LittleEndian.AppendUint64(p, uint64(evr.DefaultRegion))
	p = binary.LittleEndian.AppendUint64(p, wireVersionLock)
	return evrFrame(frameLegacyRegistration, p)
}

// registrationFields writes a GameServerRegistrationMessage by field number, leaving out what is zero as every encoder
// of it does.
type registrationFields struct{ b []byte }

func (f *registrationFields) text(num protowire.Number, v string) *registrationFields {
	if v != "" {
		f.b = protowire.AppendString(protowire.AppendTag(f.b, num, protowire.BytesType), v)
	}
	return f
}

func (f *registrationFields) number(num protowire.Number, v uint64) *registrationFields {
	if v != 0 {
		f.b = protowire.AppendVarint(protowire.AppendTag(f.b, num, protowire.VarintType), v)
	}
	return f
}

func (f *registrationFields) packedFixed64(num protowire.Number, vs ...uint64) *registrationFields {
	var packed []byte
	for _, v := range vs {
		packed = protowire.AppendFixed64(packed, v)
	}
	f.b = protowire.AppendBytes(protowire.AppendTag(f.b, num, protowire.BytesType), packed)
	return f
}

// frame puts the registration in an Envelope (field 5, after a cid when there is one) and that in the protobuf frame.
func (f *registrationFields) frame(cid string) []byte {
	var env []byte
	if cid != "" {
		env = protowire.AppendString(protowire.AppendTag(env, 1, protowire.BytesType), cid)
	}
	env = protowire.AppendBytes(protowire.AppendTag(env, 5, protowire.BytesType), f.b)
	return evrFrame(frameProtobufEnvelope, env)
}

// echoRSRegistrationFrame is the registration Echo-RS v0.8.3 sends once the backend has shown it is nakama and the
// server has a list of levels (src/upstream.rs, nakama_registration): the legacy fields and the levels.
func echoRSRegistrationFrame(serverID uint64, internalIP net.IP, port uint16, levels ...evr.Symbol) []byte {
	symbols := make([]uint64, 0, len(levels))
	for _, l := range levels {
		symbols = append(symbols, uint64(l))
	}
	f := &registrationFields{}
	f.number(2, serverID).text(3, internalIP.String()).number(4, uint64(port)).
		number(5, uint64(evr.DefaultRegion)).number(6, wireVersionLock).packedFixed64(9, symbols...)
	return f.frame(uuid.Must(uuid.NewV4()).String())
}

// echoRSQuery is what Echo-RS adds to the ServerDB address (src/upstream.rs, with_features).
const echoRSQuery = "&features=save_loadout,server_mute"

// registrationRig is a backend that game servers can register with: the real acceptor, session, pipeline, tracker and
// stream manager, with the test database for the host's guild membership.
type registrationRig struct {
	url     string
	token   string // the host's session token
	key     string // the server key, with which a game client connects
	nk      *RuntimeGoNakamaModule
	guilds  *GuildGroupRegistry
	evr     *EvrPipeline
	host    uuid.UUID
	guild   uuid.UUID
	port    uint16 // a UDP port that answers the backend's ping as a game server does
	metrics *recordingMetrics
	tracker Tracker
}

// parkingMatches gives a registered server its first, empty match.
type parkingMatches struct {
	*mockFollowMatchRegistry
	node string
}

func (r *parkingMatches) CreateMatch(context.Context, RuntimeMatchCreateFunction, string, map[string]interface{}) (string, error) {
	return uuid.Must(uuid.NewV4()).String() + "." + r.node, nil
}

func (r *parkingMatches) JoinAttempt(context.Context, uuid.UUID, string, uuid.UUID, uuid.UUID, string, int64, map[string]string, string, string, string, map[string]string) (bool, bool, bool, string, string, []*MatchPresence) {
	return true, true, true, "", "", nil
}

func newRegistrationRig(t *testing.T, logger *zap.Logger) *registrationRig {
	t.Helper()
	db := NewDB(t)
	t.Cleanup(func() { _ = db.Close() })

	// The host: a member of one guild, with its server host role.
	const hostRole = "100000000000000001"
	host := uuid.Must(uuid.NewV4())
	InsertUser(t, db, host)
	group, err := CreateGroup(context.Background(), zap.NewNop(), db, host, host, "guild-"+host.String(), GuildGroupLangTag, "", "",
		`{"guild_id":"100000000000000002"}`, true, 100)
	require.NoError(t, err)
	gg, err := NewGuildGroup(group, &GuildGroupState{GroupID: group.Id, RoleCache: map[string]map[string]bool{hostRole: {host.String(): true}}})
	require.NoError(t, err)
	gg.RoleMap.ServerHost = hostRole
	guilds := &GuildGroupRegistry{guildGroups: atomic.NewPointer(&map[string]*GuildGroup{}), inheritanceMap: atomic.NewPointer(&map[string][]string{})}
	guilds.Add(gg)
	return startRegistrationRig(t, logger, db, guilds, host, gg.ID())
}

// startRegistrationRig starts the backend's process, with nothing in memory, on a database and the guilds in it.
func startRegistrationRig(t *testing.T, logger *zap.Logger, db *sql.DB, guilds *GuildGroupRegistry, host, guild uuid.UUID) *registrationRig {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := NewConfig(zap.NewNop())
	cfg.GetRuntime().Environment = map[string]string{locationIPEnv: "203.0.113.9"} // or it asks the internet for its own address
	marshaler, unmarshaler := &protojson.MarshalOptions{}, &protojson.UnmarshalOptions{}
	metrics := newRecordingMetrics()
	sessions := NewLocalSessionRegistry(metrics)
	statuses := NewLocalStatusRegistry(zap.NewNop(), cfg, sessions, marshaler)
	tracker := StartLocalTracker(zap.NewNop(), cfg, sessions, statuses, metrics, marshaler)
	t.Cleanup(tracker.Stop)
	tracker.SetMatchJoinListener(func(uuid.UUID, []*MatchPresence) {})
	tracker.SetMatchLeaveListener(func(uuid.UUID, []*MatchPresence) {})
	tracker.SetPartyJoinListener(func(uuid.UUID, []*Presence) {})
	tracker.SetPartyLeaveListener(func(uuid.UUID, []*Presence) {})

	ipInfo, err := NewIPInfoCache(zap.NewNop(), metrics)
	require.NoError(t, err)
	attempts := NewLocalLoginAttemptCache()
	t.Cleanup(attempts.Stop)
	evrPipeline := &EvrPipeline{
		ctx: ctx, node: cfg.GetName(), logger: logger, runtimeLogger: NewRuntimeGoLogger(zap.NewNop()), db: db, config: cfg,
		internalIP: net.IPv4(127, 0, 0, 1), sessionRegistry: sessions, placeholderEmail: "null.example.com", loginAttemptCache: attempts,
		discordCache: &DiscordIntegrator{ctx: ctx, logger: zap.NewNop(), db: db, idcache: &MapOf[string, string]{}}, guildGroupRegistry: guilds, ipInfoCache: ipInfo,
		messageCache: &MapOf[string, evr.Message]{}, lobbyErrorAudit: func(context.Context, string, string) error { return nil },
		loginRestoreSem: make(chan struct{}, maxLoginRestores),
		nk: &RuntimeGoNakamaModule{
			logger: zap.NewNop(), db: db, config: cfg, metrics: metrics, node: cfg.GetName(),
			sessionRegistry: sessions, statusRegistry: statuses, tracker: tracker,
			streamManager: NewLocalStreamManager(cfg, sessions, tracker),
			matchRegistry: &parkingMatches{mockFollowMatchRegistry: newMockFollowMatchRegistry(), node: cfg.GetName()},
			storageIndex:  unindexedStorage{}, leaderboardCache: NewLocalLeaderboardCache(ctx, zap.NewNop(), zap.NewNop(), db),
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(NewSocketWsAcceptor(logger, cfg, sessions, NewLocalSessionCache(3600, 3600), statuses,
		closeTestMatchmaker{}, tracker, metrics, &Runtime{eventFunctions: &RuntimeEventFunctions{}}, marshaler, unmarshaler,
		&Pipeline{node: cfg.GetName(), db: db}, evrPipeline, emptyStorageIndex{})))
	t.Cleanup(srv.Close)

	token, _ := generateTokenWithExpiry(cfg.GetSession().EncryptionKey, uuid.Must(uuid.NewV4()).String(), time.Now().Unix(),
		host.String(), "host", nil, time.Now().Add(time.Hour).Unix())
	return &registrationRig{
		url: "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?format=evr", token: token, key: cfg.GetSocket().ServerKey, nk: evrPipeline.nk,
		guilds: guilds, evr: evrPipeline, host: host, guild: guild, port: answerServerPings(t), metrics: metrics, tracker: tracker,
	}
}

// unindexedStorage is a storage index that takes every write and finds nothing.
type unindexedStorage struct{ emptyStorageIndex }

func (unindexedStorage) Write(context.Context, []*api.StorageObject) (int, int) { return 0, 0 }
func (unindexedStorage) Delete(context.Context, StorageOpDeletes) int           { return 0 }

// answerServerPings answers the backend's 16-byte UDP ping, as a game server's port does, and returns the port.
func answerServerPings(t *testing.T) uint16 {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 64)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n == 16 {
				binary.LittleEndian.PutUint64(buf[:8], 0x4F7AE556E0B77891) // the acknowledge symbol; the token goes back as it came
				_, _ = conn.WriteToUDP(buf[:16], from)
			}
		}
	}()
	return uint16(conn.LocalAddr().(*net.UDPAddr).Port)
}

// registrationAnswer is what a game server saw after it sent its registration.
type registrationAnswer struct {
	success       *rtapi.GameServerRegistrationSuccessMessage // the protobuf success
	legacySuccess *evr.BroadcasterRegistrationSuccess
	err           *rtapi.Error // the protobuf error
	legacyFailure []byte       // the payload of the legacy failure, its code byte
	closed        bool         // the backend closed the socket
}

// register connects as the rig's host, sends one frame and reads until the registration is answered with a success (the
// socket then stays open until the test ends) or the backend closes the socket.
func (r *registrationRig) register(t *testing.T, query string, frame []byte) registrationAnswer {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(r.url+query, http.Header{"Authorization": {"Bearer " + r.token}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, frame))

	var a registrationAnswer
	for a.success == nil || a.legacySuccess == nil {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
		_, data, err := conn.ReadMessage()
		if err != nil {
			require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "no answer and no close in 20 seconds")
			a.closed = true
			return a
		}
		msgs, err := evr.ParsePacket(data)
		require.NoError(t, err)
		for _, m := range msgs {
			switch m := m.(type) {
			case *evr.NEVRProtobufMessageV1:
				env := &rtapi.Envelope{}
				require.NoError(t, proto.Unmarshal(m.Payload, env))
				if s := env.GetGameServerRegistrationSuccess(); s != nil {
					a.success = s
				}
				if e := env.GetError(); e != nil {
					a.err = e
				}
			case *evr.BroadcasterRegistrationSuccess:
				a.legacySuccess = m
			case *evr.BroadcasterRegistrationFailure:
				// Off the wire: decoding this message drops the code.
				a.legacyFailure = framePayload(t, data, uint64(m.Symbol()))
			}
		}
	}
	return a
}

// framePayload is the payload of the first message with this symbol in what the backend wrote.
func framePayload(t *testing.T, data []byte, symbol uint64) []byte {
	t.Helper()
	for len(data) >= 24 {
		n := binary.LittleEndian.Uint64(data[16:24])
		require.LessOrEqual(t, n, uint64(len(data)-24))
		if binary.LittleEndian.Uint64(data[8:16]) == symbol {
			return data[24 : 24+n]
		}
		data = data[24+n:]
	}
	t.Fatalf("no message %#x", symbol)
	return nil
}

// presence is the server's entry in its host's guild, as matchmaking reads it.
func (r *registrationRig) presence(t *testing.T, serverID uint64) *GameServerPresence {
	t.Helper()
	for _, p := range r.tracker.ListByStream(PresenceStream{Mode: StreamModeGameServer, Subject: r.guild}, true, true) {
		g := &GameServerPresence{}
		require.NoError(t, json.Unmarshal([]byte(p.Meta.Status), g))
		if g.ServerID == serverID {
			return g
		}
	}
	return nil
}

// The two kinds of game server the service is for register with the settings a fresh service has: a legacy native server
// and Echo-RS, the latter with both of the registrations it sends. Each gets the success its own code waits for and its
// entry in the host's guild. Nothing in this test is newer than the block on nevr game servers, so the same test on the
// handler from before it shows the same registrations.
func TestLegacyNativeAndEchoRSServersRegister(t *testing.T) {
	rig := newRegistrationRig(t, zap.NewNop())
	lan := net.IPv4(192, 168, 1, 5)
	arena, fission := evr.ToSymbol("mpl_arena_a"), evr.ToSymbol("mpl_combat_fission")

	tests := []struct {
		name      string
		query     string
		serverID  uint64
		frame     func(serverID uint64) []byte
		features  []string
		installed []evr.Symbol
	}{
		{
			name:     "legacy native server (EchoRelay's pnsradgameserver.dll)",
			serverID: 0x5EB3_0000_0000_0001,
			frame:    func(id uint64) []byte { return legacyRegistrationFrame(id, lan, rig.port) },
		},
		{
			name:     "Echo-RS, legacy registration",
			query:    echoRSQuery,
			serverID: 1<<16 | uint64(rig.port),
			frame:    func(id uint64) []byte { return legacyRegistrationFrame(id, lan, rig.port) },
			features: []string{"save_loadout", "server_mute"},
		},
		{
			name:     "Echo-RS, protobuf registration with its levels",
			query:    echoRSQuery,
			serverID: 2<<16 | uint64(rig.port),
			frame: func(id uint64) []byte {
				return echoRSRegistrationFrame(id, lan, rig.port, arena, fission)
			},
			features:  []string{"save_loadout", "server_mute"},
			installed: []evr.Symbol{arena, fission},
		},
	}
	t.Run("servers", func(t *testing.T) {
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel() // each registration waits two seconds for the server to start
				a := rig.register(t, tc.query, tc.frame(tc.serverID))
				require.Nil(t, a.err)
				require.Nil(t, a.legacyFailure)
				require.False(t, a.closed, "the backend closed the socket of a server it should keep")
				require.Equal(t, tc.serverID, a.success.ServerId)
				require.Equal(t, "127.0.0.1", a.success.ExternalIpAddress)
				require.Equal(t, tc.serverID, a.legacySuccess.ServerId)

				g := rig.presence(t, tc.serverID)
				require.NotNil(t, g, "the server is not in its host's guild")
				require.Equal(t, rig.host, g.OperatorID)
				require.Equal(t, "192.168.1.5", g.Endpoint.InternalIP.String())
				require.Equal(t, "127.0.0.1", g.Endpoint.ExternalIP.String())
				require.Equal(t, rig.port, g.Endpoint.Port)
				require.Equal(t, evr.Symbol(wireVersionLock), g.VersionLock)
				require.ElementsMatch(t, tc.features, g.Features)
				require.Equal(t, tc.installed, g.InstalledLevels)
				require.False(t, g.NativeSupport)
				require.Empty(t, g.NativeVersion)
				require.Contains(t, g.RegionCodes, "default")
			})
		}
	})
	require.Zero(t, rig.metrics.count("gameserver_registration_refused"))
}
