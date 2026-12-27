package server

import (
	"context"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
)

// overtaken is a session registry in which a session is found only when it is gone: what a goroutine sees that another one
// overtakes.
type overtaken struct {
	SessionRegistry
	on atomic.Bool
}

func (r *overtaken) Get(id uuid.UUID) Session {
	for r.on.Load() && r.SessionRegistry.Get(id) != nil {
		time.Sleep(time.Millisecond)
	}
	return r.SessionRegistry.Get(id)
}

// requireOver is that a login is over: nobody holds it, it is not stored, and no socket is given it.
func requireOver(t *testing.T, rig *registrationRig, loginID uuid.UUID, xpid evr.EvrId) {
	t.Helper()
	require.Eventually(t, func() bool { return rig.loginSession(loginID) == nil }, 10*time.Second, 5*time.Millisecond, "somebody holds the login")
	require.Eventually(t, func() bool { n, _ := rig.storedLogins(t, "xpid", xpid.String()); return n == 0 }, 5*time.Second, 10*time.Millisecond, "the login is stored")
	for _, request := range []evr.Message{profileRequest(loginID, xpid), findRequest(loginID, xpid)} {
		socket := rig.openSocket(t)
		socket.send(t, request)
		require.Zero(t, socket.answer(t), "%T was answered", request)
	}
	require.Nil(t, rig.loginSession(loginID))
}

// The matching socket that holds a login is a player's match session as well, and is closed as either. The stored login is
// deleted whichever comes first.
func TestModeratorsDisconnectOfTheMatchingSocketThatHoldsTheLogin(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
	rig = rig.restart(t)
	registry := &overtaken{SessionRegistry: rig.nk.sessionRegistry}
	rig.nk.sessionRegistry = registry
	matching := rig.openSocket(t)
	matching.send(t, findRequest(loginID, xpid))
	require.Equal(t, answerFindRefused, matching.answer(t))
	holder := rig.loginSession(loginID)
	rig.tracker.Track(holder.Context(), holder.id, PresenceStream{Mode: StreamModeService, Subject: rig.host, Label: StreamLabelMatchService}, rig.host, PresenceMeta{Format: SessionFormatEVR})

	registry.on.Store(true)
	n, err := DisconnectUserID(context.Background(), rig.nk, rig.host.String(), false, true, false)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Zero(t, matching.answer(t))
	requireOver(t, rig, loginID, xpid)
}

// A player who is disconnected while their game is not connected, or at the very moment it is given its login back, does
// not come back with that login.
func TestModeratorsDisconnectOfAPlayerWhoComesBack(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	t.Run("before", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		rig = rig.restart(t)
		n, err := DisconnectUserID(context.Background(), rig.nk, rig.host.String(), false, true, false)
		require.NoError(t, err)
		require.Zero(t, n)
		requireOver(t, rig, loginID, xpid)
	})
	t.Run("while the login is given back", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		db, log := logStatements(t, rig.nk.db)
		rig = startRegistrationRig(t, zap.NewNop(), db, rig.guilds, rig.host, rig.guild)
		var looked, disconnected atomic.Bool
		log.onEach(func(s sentStatement) {
			if strings.HasPrefix(s.text, "SELECT") && strings.Contains(s.args, "StoredLogins") {
				looked.Store(true)
			} else if looked.Load() && disconnected.CompareAndSwap(false, true) {
				_, _ = DisconnectUserID(context.Background(), rig.nk, rig.host.String(), false, true, false)
			}
		})
		socket := rig.openSocket(t)
		socket.send(t, profileRequest(loginID, xpid))
		require.Zero(t, socket.answer(t), "the login was given back")
		require.True(t, disconnected.Load())
		require.Equal(t, "ended", rig.lastRestore())
		requireOver(t, rig, loginID, xpid)
	})
	// A disconnect that kicks first closes the sockets five seconds after it looked for them.
	t.Run("while the login is stored", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		db, log := logStatements(t, rig.nk.db)
		rig = startRegistrationRig(t, zap.NewNop(), db, rig.guilds, rig.host, rig.guild)
		var disconnected atomic.Bool
		log.onEach(func(s sentStatement) {
			if strings.HasPrefix(s.text, "SELECT u.id, u.password FROM user_device") && disconnected.CompareAndSwap(false, true) {
				_, _ = DisconnectUserID(context.Background(), rig.nk, rig.host.String(), true, true, false)
			}
		})
		socket := rig.openSocket(t)
		loginID, _ := socket.logIn(t, xpid, loginProfileJSON(questBuild))
		require.True(t, disconnected.Load())
		n, _ := rig.storedLogins(t, "xpid", xpid.String())
		require.Equal(t, 1, n)
		require.Zero(t, socket.answer(t))
		requireOver(t, rig, loginID, xpid)
	})
	t.Run("while the login socket comes to the matching socket", func(t *testing.T) {
		rig := newRegistrationRig(t, zap.NewNop())
		xpid := rig.linkedHeadset(t)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		rig = rig.restart(t)
		matching := rig.openSocket(t)
		matching.send(t, findRequest(loginID, xpid))
		require.Equal(t, answerFindRefused, matching.answer(t))
		n, err := DisconnectUserID(context.Background(), rig.nk, rig.host.String(), true, true, false)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		login := rig.openSocket(t)
		login.send(t, remoteLog(xpid))
		login.send(t, profileRequest(loginID, xpid))
		require.Zero(t, login.answer(t), "the login socket is served")
		require.Zero(t, matching.answer(t))
		requireOver(t, rig, loginID, xpid)
	})
}

// However a moderator's disconnect falls into a game's return, nobody has the login after it.
func TestModeratorsDisconnectIsFinal(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{RestoreLoginSessions: true})
	first := newRegistrationRig(t, zap.NewNop())
	for range 30 {
		rig := first
		xpid := rig.linkedHeadset(t)
		loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))
		rig = rig.restart(t)
		var over atomic.Bool
		var game sync.WaitGroup
		for _, request := range []evr.Message{findRequest(loginID, xpid), profileRequest(loginID, xpid)} {
			game.Add(1)
			go func() {
				defer game.Done()
				for last := false; !last; {
					last = over.Load() // once more after it
					socket := rig.openSocket(t)
					socket.send(t, remoteLog(xpid))
					socket.send(t, request)
					_ = socket.answer(t)
					if rand.IntN(2) == 0 {
						_ = socket.conn.Close()
					}
				}
			}()
		}
		time.Sleep(time.Duration(rand.IntN(12)) * time.Millisecond)
		_, err := DisconnectUserID(context.Background(), rig.nk, rig.host.String(), false, true, false)
		require.NoError(t, err)
		over.Store(true)
		game.Wait()
		requireOver(t, rig, loginID, xpid)
	}
}
