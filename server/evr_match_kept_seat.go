package server

import (
	"time"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// Seats of players the game server still has.
//
// A player has two connections: one to this process and one to their game server. Losing the first says nothing about the
// second. A game server with the "resume_match" feature lets such a player play on, and says so when they leave it. Until
// then their seat is taken, whatever this process sees: giving it to somebody else makes a team of five.
//
// The seat is the player's reconnect reservation, which every seat check counts. On these servers it outlives the crash
// recovery window. What else happens at the end of the window (the way back into the match, the early quit) still does.
//
// A game that crashed loses both connections: this one at once, the other when the game server gives up on it 12 seconds
// later. That report is a timeout and not a leave, and the player may be starting their game again: they have the window they
// always had.
//
// The players of a resumed match (evr_match_resume.go) are kept the same way, but in presenceMap, because this process
// never saw them leave. A player whose connection was seen to drop has left it, with all that follows from that.

// maxKeptSeat is how long a seat is kept without a word from the game server. It reports everybody who leaves, a silent
// player after 12 seconds, and the end of the match, so this is only for a report that got lost. It is longer than any public
// match, because a seat given up during one is the fifth player again: the longest Arena round a guild can set, and ten
// minutes for what is around it.
const maxKeptSeat = MaxPublicArenaRoundLengthSeconds*time.Second + 10*time.Minute

// keepsSeats is whether a lost player's seat waits for the game server's word: in the matches with teams that strangers are
// sent into. A social lobby or a private match has no team to overfill.
func (s *MatchLabel) keepsSeats() bool {
	return (s.Mode == evr.ModeArenaPublic || s.Mode == evr.ModeCombatPublic) && s.resumable()
}

// awaitServer makes a new reservation wait for the game server's word that the player left, unless it was here first.
func (s *MatchLabel) awaitServer(rr *reconnectReservation) {
	rr.Since = time.Now()
	if !s.keepsSeats() {
		return
	}
	code, left := s.leftServer[rr.Presence.EntrantID]
	delete(s.leftServer, rr.Presence.EntrantID)
	rr.OnServer, rr.Freed = !left, left && !wentSilent(code)
}

// wentSilent is whether the game server's code for a player who left says that it stopped hearing from their game.
func wentSilent(code int32) bool {
	return code == int32(rtapi.LobbyEntrantRemovedMessage_CODE_TIMEOUT)
}

// entrantLeftServer takes the game server's word that a player left it. It reports whether that freed a seat.
func (s *MatchLabel) entrantLeftServer(logger runtime.Logger, entrantID uuid.UUID, code int32) bool {
	for uid, rr := range s.reconnectReservations {
		if !rr.OnServer || rr.Presence.EntrantID != entrantID {
			continue
		}
		rr.OnServer = false
		if !rr.Kept && wentSilent(code) {
			return false // the window runs out as it does without the feature
		}
		if rr.Kept {
			delete(s.reconnectReservations, uid)
		} else {
			rr.Freed = true
		}
		s.logSeat(logger, rr).Info("Game server says the player left. Seat freed.")
		return true
	}
	if !s.keepsSeats() {
		return false
	}
	// A game that is closed drops both connections at once, and the match may hear of this one first.
	for _, p := range s.presenceMap {
		if p.EntrantID == entrantID {
			if s.leftServer == nil {
				s.leftServer = make(map[uuid.UUID]int32)
			}
			s.leftServer[entrantID] = code
			break
		}
	}
	return false
}

func (s *MatchLabel) logSeat(logger runtime.Logger, rr *reconnectReservation) runtime.Logger {
	return logger.WithFields(map[string]any{
		"mid":            s.ID.UUID.String(),
		"uid":            rr.UserID,
		"reservation_id": rr.ID,
		"role_alignment": rr.Presence.RoleAlignment,
		"held_s":         int(time.Since(rr.Since).Seconds()),
	})
}
