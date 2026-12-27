package server

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// beforeLogin remembers every field that a login writes: after a login that went all the way, of a player who has all rights,
// the socket is as it was before. A field that a login comes to write and beforeLogin does not know fails here.
func TestEverythingALoginWritesIsUndone(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{EnableSessionDebug: true})
	rig := newRegistrationRig(t, zap.NewNop())
	player := rig.player(t, "")
	(&sessionVarsEnv{db: rig.nk.db}).rights(t, player.id.String(), GroupGlobalDevelopers, GroupGlobalOperators)
	socket, session := rig.socketWith(t, player, byNothing)
	params, _ := LoadParams(session.Context())
	before, undo := onSocket(session), beforeLogin(session, params)
	require.Equal(t, player.id, rig.loggedIn(t, logIn(t, socket.conn, player.headset)))

	var written []string
	for field, value := range onSocket(session) {
		if value != before[field] {
			written = append(written, field)
		}
	}
	require.Subset(t, written, []string{"user", "username", "context", "logger", "xpID", "loginSession", "loginPayload", "profile", "guildGroups",
		"isGlobalDeveloper", "isGlobalOperator", "enableAllRemoteLogs", "enforcementUserIDs", "matchmakingSettings", "latencyHistory", "earlyQuitConfig"})
	undo()
	require.Equal(t, before, onSocket(session))
}
