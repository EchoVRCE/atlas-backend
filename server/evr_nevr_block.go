package server

import (
	"fmt"
	"time"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

// The families of nevr game server (nevrGameServerFamily).
const (
	NEVRGameServerRuntime = "nevr-runtime"
	NEVRGameServerRust    = "nevr-server-rs"
)

// nevrGameServerFamily names the nevr family a game server registration comes from, "" for any other server. A
// registration does not say what wrote it, so each family is told by the fields that only it sends:
//
//   - nevr-runtime (every release since v3.0.0) fills login_session_id with the text of its login session's GUID, all
//     zeros when it has none. So any text counts, zeros too. (gameserverRegistrationRequest calls a server native only
//     for a UUID that is not nil; by that a nevr-runtime server without a login would pass.)
//   - nevr-server-rs sends its version, and no version lock.
//
// The servers that stay send neither. EchoRelay's pnsradgameserver.dll sends the 40-byte legacy message, which has no
// field for either. Echo-RS sends that message too or, to add the levels it can load, the same fields in the protobuf
// message, so the frame a registration arrives in tells nothing.
//
// This goes by what a server declares about itself.
func nevrGameServerFamily(msg *rtapi.GameServerRegistrationMessage) string {
	switch {
	case msg.GetLoginSessionId() != "":
		return NEVRGameServerRuntime
	case msg.GetVersion() != "" && msg.GetVersionLock() == 0:
		return NEVRGameServerRust
	}
	return ""
}

// refuseNEVRGameServer refuses the registration of a nevr game server, unless the service settings accept them
// (refuse_nevr_game_servers false), and reports whether it did. The host gets the two answers of any refused
// registration (see errFailedRegistration): the protobuf error with the reason, which nevr-server-rs logs, and the
// legacy failure with a code, which is what nevr-runtime logs. The code is Restricted, which no other refusal sends.
func refuseNEVRGameServer(logger *zap.Logger, session *sessionWS, msg *rtapi.GameServerRegistrationMessage) bool {
	family := nevrGameServerFamily(msg)
	if family == "" || !ServiceSettings().RefusesNEVRGameServers() {
		return false
	}
	reason := fmt.Sprintf("%s game servers are not accepted by this service", family)

	logger.Warn("Refused nevr game server",
		zap.String("reason", reason),
		zap.String("server_family", family),
		zap.String("server_version", msg.GetVersion()),
		zap.Uint64("server_id", msg.GetServerId()),
		zap.String("operator_id", session.UserID().String()),
		zap.String("client_ip", session.ClientIP()))
	session.metrics.CustomCounter("gameserver_registration_refused", map[string]string{"reason": "nevr", "server_family": family}, 1)

	answer := []evr.Message{
		evr.NewBroadcasterRegistrationFailure(evr.BroadcasterRegistration_Restricted),
		evr.NewSTcpConnectionUnrequireEvent(),
	}
	if msg, err := evr.NewNEVRProtobufMessageV1(&rtapi.Envelope{
		Message: &rtapi.Envelope_Error{
			Error: &rtapi.Error{Code: int32(rtapi.Error_CODE_REGISTRATION_FAILED), Message: reason},
		},
	}); err == nil {
		answer = append([]evr.Message{msg}, answer...)
	}
	if err := session.writeEvrNow(answer...); err != nil {
		logger.Warn("Failed to send the refusal to the game server", zap.Error(err))
	}
	session.Close(reason, runtime.PresenceReasonDisconnect)
	return true
}

// defaultNEVRClientUpdateMessage is what the player of a refused nevr-runtime client is shown. The login screen shows
// four lines (see formatLoginErrorMessage): the player's name, "update required:" and two of 60 characters.
const defaultNEVRClientUpdateMessage = "The nEVR client is no longer supported here.\nInstall EVR-Runtime to play."

// refuseNEVRClient returns the update-required error for the login of a client that declares nevr-runtime while the
// service settings ask for it (require_nevr_client_update), and nil for any other login: the stock game, EVR-Runtime,
// and a client that declares both, which is EVR-Runtime (see LoginProfile.RuntimeKind).
//
// The client says what it is. A nevr-runtime older than v3.3.0 declares nothing and passes as the stock game. A nevr
// game server logs in with the same declaration and is refused here too, but it goes on to register without a login, so
// it is refuseNEVRGameServer that turns it away.
func refuseNEVRClient(logger *zap.Logger, session *sessionWS, profile *evr.LoginProfile) error {
	settings := ServiceSettings()
	if !settings.RequireNEVRClientUpdate || profile.RuntimeKind() != evr.RuntimeKindNEVR {
		return nil
	}
	logger.Info("Rejected login: nevr-runtime client, update required",
		zap.String("client_ip", session.ClientIP()),
		zap.String("runtime_version", profile.RuntimeVersion()),
		zap.String("runtime_build", profile.RuntimeBuild()))
	session.metrics.CustomCounter("login_update_required", map[string]string{"runtime": evr.RuntimeKindNEVR}, 1)

	message := settings.NEVRClientUpdateMessage
	if message == "" {
		message = defaultNEVRClientUpdateMessage
	}
	return NewLobbyError(UpdateRequired, message)
}

// writeEvrNow writes messages to the socket before it returns. SendEvr only queues them, and Close drops what is still
// queued, so a last word before a Close goes this way. It overtakes anything queued earlier.
func (s *sessionWS) writeEvrNow(messages ...evr.Message) error {
	payload, err := evr.Marshal(messages...)
	if err != nil {
		return err
	}
	s.Lock()
	defer s.Unlock()
	if s.stopped {
		return nil
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(s.writeWaitDuration)); err != nil {
		return err
	}
	return s.conn.WriteMessage(s.wsMessageType, payload)
}
