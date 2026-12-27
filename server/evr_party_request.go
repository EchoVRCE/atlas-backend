package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// Party requests: a player in the menu asks a friend who is in a lobby or match to be let into their
// party (EVR-Runtime's "Request invite"). The friend's game shows it on the tablet; on a yes their
// runtime invites the asker with the ordinary in-game invite, so the friend leads the party. Requests
// live here, in memory, for partyRequestLife.

const (
	partyRequestLife      = 2 * time.Minute
	partyRequestPerMinute = 10
	partyRequestsKept     = 10 // per player asked
)

type partyRequest struct {
	from uuid.UUID
	name string
	at   time.Time
}

// partyRequestBook is who asked whom, newest first.
type partyRequestBook struct {
	mu       sync.Mutex
	requests map[uuid.UUID][]partyRequest // by the player asked
}

// kept drops what is too old, and `without`. Called with the lock held.
func (b *partyRequestBook) kept(target, without uuid.UUID, now time.Time) []partyRequest {
	out := []partyRequest{}
	for _, r := range b.requests[target] {
		if r.from != without && now.Sub(r.at) < partyRequestLife {
			out = append(out, r)
		}
	}
	return out
}

func (b *partyRequestBook) store(target uuid.UUID, list []partyRequest) {
	if len(list) == 0 {
		delete(b.requests, target)
		return
	}
	b.requests[target] = list
}

func (b *partyRequestBook) add(target uuid.UUID, r partyRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id := range b.requests { // a player who never answers leaves nothing behind
		b.store(id, b.kept(id, uuid.Nil, r.at))
	}
	list := append([]partyRequest{r}, b.kept(target, r.from, r.at)...)
	b.store(target, list[:min(len(list), partyRequestsKept)])
}

func (b *partyRequestBook) list(target uuid.UUID, now time.Time) []partyRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kept(target, uuid.Nil, now)
}

// take removes the request and reports whether it was still open.
func (b *partyRequestBook) take(target, from uuid.UUID, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	open, left := b.kept(target, uuid.Nil, now), b.kept(target, from, now)
	b.store(target, left)
	return len(left) < len(open)
}

var (
	partyRequests       = &partyRequestBook{requests: map[uuid.UUID][]partyRequest{}}
	partyRequestLimiter = newAskLimiter(partyRequestPerMinute)
)

// PartyRequestRPC (party/request) asks a friend to let the caller into their party. Request
// {"user_id"}, response {"account_id"}: whose invite the caller's client may take. FailedPrecondition
// not_in_game, not_friends, target_offline, target_outdated, target_in_menu, same_party, party_full;
// ResourceExhausted rate_limited.
func PartyRequestRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, goNK, err := rpcCaller(ctx, nk)
	if err != nil {
		return "", err
	}
	target, err := rpcTarget(payload, userID)
	if err != nil {
		return "", err
	}
	refuse := func(why string) (string, error) { return "", runtime.NewError(why, StatusFailedPrecondition) }
	mine := gameLoginSessions(nk, goNK.sessionRegistry, userID)
	if len(mine) == 0 {
		return refuse("not_in_game")
	}
	edges, err := friendEdges(ctx, db, userID, []string{target.String()})
	if err != nil {
		logger.WithFields(map[string]any{"uid": userID.String(), "error": err}).Error("Party request: friends not read")
		return "", runtime.NewError("party requests are unavailable", StatusInternalError)
	}
	if state, ok := edges[target.String()]; !ok || state != FriendStateFriends {
		return refuse("not_friends")
	}
	theirs := gameLoginSessions(nk, goNK.sessionRegistry, target)
	if len(theirs) == 0 {
		return refuse("target_offline")
	}
	var session *sessionWS // the one whose runtime can show it
	for _, s := range theirs {
		if params, ok := LoadParams(s.Context()); ok && params.SocialLevel() >= 1 {
			session = s
			break
		}
	}
	if session == nil {
		return refuse("target_outdated")
	}
	lookup := &EvrPipeline{db: db, nk: goNK} // the lookups below read nothing else of it
	if lookup.userCurrentMatch(ctx, target) == nil {
		return refuse("target_in_menu")
	}
	if _, _, theirParty, _ := gameSessionInSNSParty(nk, goNK.sessionRegistry, target); !theirParty.IsNil() {
		if _, _, myParty, _ := gameSessionInSNSParty(nk, goNK.sessionRegistry, userID); myParty == theirParty {
			return refuse("same_party")
		}
		if ph, ok := goNK.partyRegistry.Get(theirParty); ok && ph.members.Size() >= ph.MaxSize {
			return refuse("party_full")
		}
	}
	if !partyRequestLimiter.allow(userID, target, time.Now()) {
		return "", runtime.NewError("rate_limited", StatusResourceExhausted)
	}

	targetAccount, err := lookup.resolveUserIDToAccountID(ctx, target)
	if err != nil {
		return refuse("target_offline")
	}
	from, err := lookup.resolveUserIDToAccountID(ctx, userID)
	if err != nil {
		return refuse("not_in_game")
	}
	var name string
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(NULLIF(display_name, ''), username) FROM users WHERE id = $1", userID).Scan(&name); err != nil {
		return "", runtime.NewError("party requests are unavailable", StatusInternalError)
	}
	partyRequests.add(target, partyRequest{from: userID, name: name, at: time.Now()})
	if err := SendEVRMessages(session, false, &evr.SNSPartyRequestNotify{AccountID: from}); err != nil {
		partyRequests.take(target, userID, time.Now())
		return refuse("target_offline")
	}
	logger.WithFields(map[string]any{"uid": userID.String(), "target_uid": target.String()}).Info("Party request sent")
	return rpcReply(map[string]string{"account_id": strconv.FormatUint(targetAccount, 10)})
}

// PartyRequestsRPC (party/requests) lists who asks to join the caller:
// {"requests":[{"id","name","stamp"}]}, newest first. The stamp tells two requests of one player apart.
func PartyRequestsRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, _, err := rpcCaller(ctx, nk)
	if err != nil {
		return "", err
	}
	type request struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Stamp string `json:"stamp"`
	}
	out := []request{}
	for _, r := range partyRequests.list(userID, time.Now()) {
		out = append(out, request{ID: r.from.String(), Name: r.name, Stamp: strconv.FormatInt(r.at.UnixNano(), 10)})
	}
	return rpcReply(map[string]any{"requests": out})
}

// PartyRequestAnswerRPC (party/request/answer) closes a request: {"user_id", "accept"}. The caller's
// client sends the invite itself. FailedPrecondition "expired" when the request is not open any more.
func PartyRequestAnswerRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, _, err := rpcCaller(ctx, nk)
	if err != nil {
		return "", err
	}
	from, err := rpcTarget(payload, userID)
	if err != nil {
		return "", err
	}
	var req struct {
		Accept bool `json:"accept"`
	}
	_ = json.Unmarshal([]byte(payload), &req) // rpcTarget read it already
	if !partyRequests.take(userID, from, time.Now()) {
		return "", runtime.NewError("expired", StatusFailedPrecondition)
	}
	logger.WithFields(map[string]any{"uid": userID.String(), "from_uid": from.String(), "accept": req.Accept}).Info("Party request answered")
	return `{"ok":true}`, nil
}
