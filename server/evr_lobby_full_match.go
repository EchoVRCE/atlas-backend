package server

import (
	"errors"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// Repeated joins of a full match.
//
// The game takes a party member to the lobby their leader is in (tabletMembersFollow). When that lobby is full it asks again
// as soon as it is refused, up to eight times a second, until a seat opens or the player leaves the party. Every ask cost the
// storage reads of the request and of lobbyAuthorize, a turn of the match, and a post to the guild's error channel.
//
// So a client that was just refused a full match is given the same answer again, from here, for fullMatchAnswerKeep. The
// first ask after that is a join like any other. Nobody is let in from here, and only a refusal for want of a seat is kept.

const (
	// fullMatchAnswerKeep is how long the answer stands. It is all that a player can lose to it: a seat that opens is seen by
	// their next real join, this much later at the most. The seat a party holds for a member who is on the way is held for 15
	// seconds or longer (MatchJoinAttempt), several times this.
	fullMatchAnswerKeep = 3 * time.Second
	// fullMatchPostEvery is how often one client's refusals by one full match are posted to the guild's error channel.
	fullMatchPostEvery = time.Minute
	// fullMatchesKept is for how many matches a client's answers are kept. A game follows one leader at a time.
	fullMatchesKept = 4
)

type fullMatchRefusal struct {
	lobbyID uuid.UUID
	role    int   // the role refused: one team can be full and the stands not
	err     error // what the client was told
	at      time.Time
	posted  time.Time
}

// fullMatchRefusals are the full matches a client was last refused. They are part of its session parameters, which its login and
// its lobby connection share, and end with them.
type fullMatchRefusals struct {
	mu   sync.Mutex
	kept [fullMatchesKept]fullMatchRefusal
	next int // the slot that the next match takes
}

// answer is what the client was told if it was refused this match as full a moment ago, and nil if the join is to be tried.
func (r *fullMatchRefusals) answer(request *evr.LobbyJoinSessionRequest, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.kept {
		k := &r.kept[i]
		if k.err != nil && k.lobbyID == request.LobbyID && k.role == request.GetEntrantRole(0) && now.Sub(k.at) < fullMatchAnswerKeep {
			return k.err
		}
	}
	return nil
}

// refused keeps the answer to a join that a full match refused in the role. It reports whether the refusal is to be posted.
func (r *fullMatchRefusals) refused(lobbyID uuid.UUID, role int, err error, now time.Time) (post bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	slot, posted := -1, time.Time{}
	for i := range r.kept {
		k := &r.kept[i]
		if k.err == nil || k.lobbyID != lobbyID {
			continue
		}
		if k.posted.After(posted) {
			posted = k.posted
		}
		if k.role == role {
			slot = i
		}
	}
	if slot < 0 {
		slot, r.next = r.next, (r.next+1)%len(r.kept)
	}
	if post = now.Sub(posted) >= fullMatchPostEvery; post {
		posted = now
	}
	r.kept[slot] = fullMatchRefusal{lobbyID: lobbyID, role: role, err: err, at: now, posted: posted}
	return post
}

// seated ends the answers for a match that the client now has a seat in: another join of it is for the seat, not for a new one.
// When it was last posted stands.
func (r *fullMatchRefusals) seated(lobbyID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.kept {
		if r.kept[i].lobbyID == lobbyID {
			r.kept[i].at = time.Time{}
		}
	}
}

// isFullMatchError is whether a join was refused because the match had no seat. Other refusals have the code ServerIsFull too.
func isFullMatchError(err error) bool {
	return errors.Is(err, ErrJoinRejectReasonLobbyFull)
}
