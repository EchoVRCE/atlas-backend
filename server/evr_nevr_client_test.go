package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The login profiles each kind of client sends (SNSLogInRequestv2), with the declaration its own code writes.
const (
	stockLoginFields = `"accountid":1,"displayname":"player","bypassauth":false,"access_token":"","nonce":"","buildversion":%BUILD%,` +
		`"lobbyversion":1701463238,"appid":1369078409873402,"publisher_lock":"rad15_live","hmdserialnumber":"1WMHH000000000","desiredclientprofileversion":9,` +
		`"system_info":{"headset_type":"Quest 3","driver_version":"","network_type":"WIFI","video_card":"","cpu":"","num_physical_cores":8,"num_logical_cores":8,"memory_total":8192,"memory_used":1024,"dedicated_gpu_memory":0}`

	// nevr-runtime v6.18.1, src/runtime/compat/login_profile.cpp; the Quest build writes the same keys into the game's own
	// profile (src/quest/login/login_rewrite.cpp).
	nevrDeclaration = `"nevr_identity":{"build":"v6.18.1-0-g061d588f","build_type":"Release","commit":"061d588f","host_version":"6.18.1","version":"6.18.1"},` +
		`"nevr_plugins":[],"nevr_social":1`
	// EVR-Runtime 0.11.10, runtime/src/login/login_pc.cpp and runtime/quest/features/login/login_quest.cpp.
	evrPCDeclaration    = `"evr_runtime":{"version":"0.11.10","build":"v0.11.10","commit":"47daef9","platform":"pc","channel":"stable","social":1}`
	evrQuestDeclaration = `"evr_runtime":{"version":"0.11.10","build":"0.11.10","platform":"quest","channel":"stable","social":1}`

	pcBuild, questBuild = "631547", "630783"
)

func loginProfileJSON(build string, declarations ...string) string {
	return "{" + strings.Join(append([]string{strings.Replace(stockLoginFields, "%BUILD%", build, 1)}, declarations...), ",") + "}"
}

// login sends one login and returns the answer to it: a LoginFailure or a LoginSuccess.
func (r *registrationRig) login(t *testing.T, xpid evr.EvrId, profile string) evr.Message {
	t.Helper()
	msgs, err := evr.ParsePacket(r.loginAnswer(t, xpid, profile))
	require.NoError(t, err)
	return msgs[0]
}

// loginAnswer connects as a game client does, with the server key, sends one login and returns what the backend writes
// back: the failure, or the success and with it the game settings.
func (r *registrationRig) loginAnswer(t *testing.T, xpid evr.EvrId, profile string) []byte {
	t.Helper()
	// The name keeps the login from asking Discord, which this backend does not have, for the player's nickname.
	conn, _, err := websocket.DefaultDialer.Dial(r.url+"&ign=player", http.Header{"Authorization": {"Bearer " + r.key}})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, loginFrame(t, xpid, profile)))

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	_, data, err := conn.ReadMessage()
	require.NoError(t, err)
	return data
}

// loginFrame is SNSLogInRequestv2: the previous session (none), platform, account, the profile and its NUL.
func loginFrame(t *testing.T, xpid evr.EvrId, profile string) []byte {
	t.Helper()
	require.True(t, json.Valid([]byte(profile)), profile)
	p := make([]byte, 16)
	p = binary.LittleEndian.AppendUint64(p, uint64(xpid.PlatformCode))
	p = binary.LittleEndian.AppendUint64(p, xpid.AccountId)
	return evrFrame(0xbdb41ea9e67b200a, append(append(p, profile...), 0))
}

// loginTestXPID is a headset's platform id that no other test uses.
func loginTestXPID() evr.EvrId {
	return evr.EvrId{PlatformCode: 4, AccountId: 1_000_000_000 + rand.Uint64N(1_000_000_000_000)}
}

// linkCode is the link code the backend keeps for a headset, "" for none.
func (r *registrationRig) linkCode(t *testing.T, xpid evr.EvrId) string {
	t.Helper()
	tickets, err := LoadLinkTickets(context.Background(), r.nk)
	require.NoError(t, err)
	for code, ticket := range tickets {
		if ticket.XPID == xpid {
			return code
		}
	}
	return ""
}

// With require_nevr_client_update on, a client that declares nevr-runtime is told to update and nothing is stored for it.
// The stock game and EVR-Runtime get past that to the next step of a login, which for the new headset each one has here is
// its link code. With the setting off, as it is on a fresh service, so does nevr-runtime.
func TestRequireNEVRClientUpdate(t *testing.T) {
	clients := []struct {
		name    string
		profile string
		nevr    bool
	}{
		{"nevr-runtime on PC", loginProfileJSON(pcBuild, nevrDeclaration), true},
		{"nevr-runtime on Quest", loginProfileJSON(questBuild, nevrDeclaration), true},
		{"nevr-runtime v3.3.0, before the social level", loginProfileJSON(pcBuild, `"nevr_identity":{"version":"3.3.0"},"nevr_plugins":"[]"`), true},
		{"stock game on PC", loginProfileJSON(pcBuild), false},
		{"stock game on Quest", loginProfileJSON(questBuild), false},
		{"EVR-Runtime on PC", loginProfileJSON(pcBuild, evrPCDeclaration), false},
		{"EVR-Runtime on Quest", loginProfileJSON(questBuild, evrQuestDeclaration), false},
		{"EVR-Runtime beside nevr-runtime", loginProfileJSON(pcBuild, nevrDeclaration, evrPCDeclaration), false},
	}
	settings := []struct {
		name string
		ServiceSettingsData
		wantMessage string // what a refused player is told, "" when nobody is refused
	}{
		{name: "on", ServiceSettingsData: ServiceSettingsData{RequireNEVRClientUpdate: true},
			wantMessage: "The nEVR client is no longer supported here.\nInstall EVR-Runtime to play."},
		{name: "on, with a message", ServiceSettingsData: ServiceSettingsData{RequireNEVRClientUpdate: true, NEVRClientUpdateMessage: "Get the new client from your server's website."},
			wantMessage: "Get the new client from your server's website."},
		{name: "off by default"},
	}
	for _, s := range settings {
		t.Run(s.name, func(t *testing.T) {
			withServiceSettings(t, &s.ServiceSettingsData)
			core, logs := observer.New(zapcore.InfoLevel)
			rig := newRegistrationRig(t, zap.New(core))
			for _, c := range clients {
				t.Run(c.name, func(t *testing.T) {
					xpid := loginTestXPID()
					before := rig.metrics.count("login_update_required")
					answer := rig.login(t, xpid, c.profile)
					require.IsType(t, &evr.LoginFailure{}, answer, "a new headset is never logged in at once")
					failure := answer.(*evr.LoginFailure)
					require.Equal(t, xpid, failure.UserId)
					counted := rig.metrics.count("login_update_required") - before
					logged := logs.FilterMessage("Rejected login: nevr-runtime client, update required").Len()
					logs.TakeAll()

					if c.nevr && s.wantMessage != "" {
						require.Equal(t, int64(1), counted)
						require.Equal(t, 1, logged)
						want := "[" + xpid.String() + "]\n update required:\n" + s.wantMessage
						require.Equal(t, want, failure.ErrorMessage)
						require.LessOrEqual(t, strings.Count(failure.ErrorMessage, "\n"), 3, "the login screen shows four lines")
						require.Empty(t, rig.linkCode(t, xpid), "a refused client was given a link code")
					} else {
						require.Zero(t, counted)
						require.Zero(t, logged)
						code := rig.linkCode(t, xpid)
						require.NotEmpty(t, code)
						require.Contains(t, failure.ErrorMessage, ">>> "+code+" <<<")
						require.NotContains(t, failure.ErrorMessage, "update required")
					}
				})
			}
		})
	}
}

// A player whose headset is linked is logged in with the setting on as with it off, on the stock game and on EVR-Runtime.
// On nevr-runtime only with it off.
func TestLinkedPlayersLogInWhileNEVRClientsMustUpdate(t *testing.T) {
	clients := []struct {
		name    string
		profile string
		nevr    bool
	}{
		{"stock game on PC", loginProfileJSON(pcBuild), false},
		{"stock game on Quest", loginProfileJSON(questBuild), false},
		{"EVR-Runtime on PC", loginProfileJSON(pcBuild, evrPCDeclaration), false},
		{"EVR-Runtime on Quest", loginProfileJSON(questBuild, evrQuestDeclaration), false},
		{"nevr-runtime on PC", loginProfileJSON(pcBuild, nevrDeclaration), true},
	}
	for _, mustUpdate := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[mustUpdate], func(t *testing.T) {
			withServiceSettings(t, &ServiceSettingsData{RequireNEVRClientUpdate: mustUpdate})
			rig := newRegistrationRig(t, zap.NewNop())
			for _, c := range clients {
				t.Run(c.name, func(t *testing.T) {
					xpid := loginTestXPID()
					_, err := rig.nk.db.Exec("INSERT INTO user_device (id, user_id) VALUES ($1, $2)", xpid.String(), rig.host)
					require.NoError(t, err)

					answer := rig.login(t, xpid, c.profile)
					if c.nevr && mustUpdate {
						require.IsType(t, &evr.LoginFailure{}, answer)
						require.Contains(t, answer.(*evr.LoginFailure).ErrorMessage, "update required")
						return
					}
					require.IsType(t, &evr.LoginSuccess{}, answer, "%v", answer)
				})
			}
		})
	}
}

// The switches as a running service gets them: from the stored settings, which it reads at boot and again every 30
// seconds, and from the service/settings RPC. A record from before them refuses nevr game servers and no client, and
// stays that way through what a first load and an unrelated edit write back.
func TestNEVRSettingsAsAServiceGetsThem(t *testing.T) {
	prevSettings, prevSignal := serviceSettings.Load(), serviceSettingsLoaded
	t.Cleanup(func() { serviceSettings.Store(prevSettings); serviceSettingsLoaded = prevSignal })
	serviceSettings.Store(nil)
	serviceSettingsLoaded = newSettingsLoadedSignal()

	ctx, logger, nk := context.Background(), NewRuntimeGoLogger(zap.NewNop()), newOCCTestNakamaModule()
	requireSettings := func(refuseServers, clientsMustUpdate bool, message string) {
		t.Helper()
		_, err := ServiceSettingsLoad(ctx, logger, nk)
		require.NoError(t, err)
		require.Equal(t, refuseServers, ServiceSettings().RefusesNEVRGameServers())
		require.Equal(t, clientsMustUpdate, ServiceSettings().RequireNEVRClientUpdate)
		require.Equal(t, message, ServiceSettings().NEVRClientUpdateMessage)
	}
	rpc := func(payload string) string {
		t.Helper()
		answer, err := ServiceSettingsRPC(ctx, logger, nil, nk, payload)
		require.NoError(t, err)
		return answer
	}

	nk.seedObject(SystemUserID, ServiceSettingsStorageCollection, ServiceSettingStorageKey, `{"link_instructions":"Type /link"}`)
	requireSettings(true, false, "")
	requireSettings(true, false, "") // what the first load wrote back

	current := rpc("")
	require.Contains(t, current, `"refuse_nevr_game_servers": null`)
	rpc(strings.Replace(current, "Type /link", "Type /link-headset", 1))
	requireSettings(true, false, "")

	edited := strings.Replace(current, `"refuse_nevr_game_servers": null`, `"refuse_nevr_game_servers": false`, 1)
	edited = strings.Replace(edited, `"require_nevr_client_update": false`, `"require_nevr_client_update": true`, 1)
	edited = strings.Replace(edited, `"nevr_client_update_message": ""`, `"nevr_client_update_message": "Get the new client."`, 1)
	rpc(edited)
	requireSettings(false, true, "Get the new client.")
}

// The message's length is checked like the other login messages'.
func TestNEVRClientUpdateMessageLength(t *testing.T) {
	const tooLong = "nevr_client_update_message must be at most 200 characters"
	s := &ServiceSettingsData{NEVRClientUpdateMessage: strings.Repeat("x", 200)}
	require.NotContains(t, validateServiceSettings(s), tooLong)
	s.NEVRClientUpdateMessage += "x"
	require.Contains(t, validateServiceSettings(s), tooLong)
}
