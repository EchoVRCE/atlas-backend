package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

// Friend requests sent from outside a match: the RECENT PLAYERS page of EVR-Runtime's friends panel
// (friends/recent, friends/request) and Discord's /friend. The player asked sees the request in the
// game, as one sent with the tablet's own button. Both share one limit per player, and so does the
// client API's POST /v2/friend, which also takes only a few accounts in one call.

const (
	friendRequestPerMinute  = 10
	friendRequestSamePlayer = 30 * time.Second // the same player again
	friendsRecentShown      = 10
	friendAddPerCall        = 10 // accounts in one POST /v2/friend; the game sends one

	friendWhereMenu  = "menu"
	friendWhereLobby = "lobby"
	friendWhereMatch = "match"
)

var (
	errFriendRequestLimited = errors.New("rate_limited")
	errFriendRequestSelf    = errors.New("cannot add yourself")
	errFriendRequestBlocked = errors.New("blocked")
	errFriendRequestUnknown = errors.New("not_found")
)

// askLimiter allows `perMinute` requests of one player to others in a minute, and one to the same
// player every friendRequestSamePlayer. It is process-local.
type askLimiter struct {
	all  *deviceAuthRateLimiter
	same *deviceAuthRateLimiter
}

func newAskLimiter(perMinute int) *askLimiter {
	return &askLimiter{all: newDeviceAuthRateLimiter(perMinute, time.Minute), same: newDeviceAuthRateLimiter(1, friendRequestSamePlayer)}
}

func (l *askLimiter) allow(from, to uuid.UUID, now time.Time) bool {
	return l.same.allow(from.String()+">"+to.String(), now) && l.all.allow(from.String(), now)
}

var friendRequestLimiter = newAskLimiter(friendRequestPerMinute)

// friendWhere is where a player in `label` is, for the friends panel's groups; nil is the main menu.
func friendWhere(label *MatchLabel) string {
	if label == nil {
		return friendWhereMenu
	}
	switch label.Mode {
	case evr.ModeSocialPublic, evr.ModeSocialPrivate, evr.ModeSocialNPE:
		return friendWhereLobby
	}
	return friendWhereMatch
}

// friendEdges is the user's relation to each of `others` that has one: user_edge's state.
func friendEdges(ctx context.Context, db *sql.DB, userID uuid.UUID, others []string) (map[string]int, error) {
	out := map[string]int{}
	if len(others) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, "SELECT destination_id, state FROM user_edge WHERE source_id = $1 AND destination_id = ANY($2::UUID[])", userID, others)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var state int
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		out[id.String()] = state
	}
	return out, rows.Err()
}

// friendAddAllowed reports whether the user may add all of `ids` now. Accepting a request that waits for
// them is free; every other account counts as one friend request.
func friendAddAllowed(ctx context.Context, db *sql.DB, userID uuid.UUID, ids []string, now time.Time) (bool, error) {
	edges, err := friendEdges(ctx, db, userID, ids)
	if err != nil {
		return false, err
	}
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, s := range ids {
		id := uuid.FromStringOrNil(s)
		if _, again := seen[id]; again {
			continue
		}
		seen[id] = struct{}{}
		if state, ok := edges[id.String()]; ok && state == int(FriendInvitationReceived) {
			continue
		}
		if !friendRequestLimiter.allow(userID, id, now) {
			return false, nil
		}
	}
	return true, nil
}

// friendRequestState is an edge as friends/recent names it.
func friendRequestState(edges map[string]int, userID string) string {
	state, ok := edges[userID]
	switch {
	case !ok:
		return "none"
	case state == FriendStateFriends:
		return "friend"
	case state == FriendInvitationSent:
		return "sent"
	case state == FriendInvitationReceived:
		return "asked"
	}
	return "none"
}

// sendFriendRequest asks `target` to be the user's friend, or says yes when they had asked first, and
// tells the target's game. It returns the relation now: "sent" or "friend". A target who blocked the
// user is not given away: nothing is stored and the answer is "sent".
func sendFriendRequest(ctx context.Context, logger *zap.Logger, db *sql.DB, nk *RuntimeGoNakamaModule, userID, target uuid.UUID) (string, error) {
	if userID == target {
		return "", errFriendRequestSelf
	}
	if !friendRequestLimiter.allow(userID, target, time.Now()) {
		return "", errFriendRequestLimited
	}
	var username string
	if err := db.QueryRowContext(ctx, "SELECT username FROM users WHERE id = $1", userID).Scan(&username); err != nil {
		return "", err
	}
	var known bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND disable_time = '1970-01-01 00:00:00 UTC')", target).Scan(&known); err != nil {
		return "", err
	}
	if !known {
		return "", errFriendRequestUnknown
	}
	edges, err := friendEdges(ctx, db, userID, []string{target.String()})
	if err != nil {
		return "", err
	}
	if state, ok := edges[target.String()]; ok {
		switch state {
		case FriendStateFriends:
			return "friend", nil
		case FriendInvitationSent:
			return "sent", nil
		case FriendStateBlocked:
			return "", errFriendRequestBlocked
		}
	}
	if err := AddFriends(ctx, logger, db, nk.tracker, nk.router, userID, username, []string{target.String()}, "{}"); err != nil {
		return "", err
	}
	edges, err = friendEdges(ctx, db, userID, []string{target.String()})
	if err != nil {
		return "", err
	}
	state, ok := edges[target.String()]
	if !ok {
		return "sent", nil // they blocked the user
	}

	p := &EvrPipeline{db: db, nk: nk} // the two lookups below read nothing else of it
	accountID, err := p.resolveUserIDToAccountID(ctx, userID)
	if err != nil {
		logger.Warn("Friend request stored, but the sender has no account id to show", zap.Error(err))
		return friendRequestState(edges, target.String()), nil
	}
	var notify evr.Message = &evr.SNSFriendInviteNotify{FriendID: accountID}
	if state == FriendStateFriends {
		notify = &evr.SNSFriendAcceptNotify{FriendID: accountID}
	}
	if err := p.sendEVRMessageByUserID(ctx, logger, target, notify); err != nil {
		logger.Warn("Friend request stored, but the player asked was not told", zap.Error(err))
	}
	return friendRequestState(edges, target.String()), nil
}

// rpcCaller is the calling user of an RPC that needs one, and the module the EVR code uses.
func rpcCaller(ctx context.Context, nk runtime.NakamaModule) (uuid.UUID, *RuntimeGoNakamaModule, error) {
	id, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	userID := uuid.FromStringOrNil(id)
	if userID.IsNil() {
		return uuid.Nil, nil, runtime.NewError("unauthenticated", StatusUnauthenticated)
	}
	goNK, ok := nk.(*RuntimeGoNakamaModule)
	if !ok || goNK.sessionRegistry == nil {
		return uuid.Nil, nil, runtime.NewError("friends are unavailable", StatusUnavailable)
	}
	return userID, goNK, nil
}

// rpcTarget is the other player a request names: {"user_id": "<nakama user id>"}.
func rpcTarget(payload string, userID uuid.UUID) (uuid.UUID, error) {
	var req struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return uuid.Nil, runtime.NewError("user_id is required", StatusInvalidArgument)
	}
	target := uuid.FromStringOrNil(req.UserID)
	if target.IsNil() || target == userID {
		return uuid.Nil, runtime.NewError("user_id of another player is required", StatusInvalidArgument)
	}
	return target, nil
}

func rpcReply(v any) (string, error) {
	out, err := json.Marshal(v)
	if err != nil {
		return "", runtime.NewError("internal error", StatusInternalError)
	}
	return string(out), nil
}

// FriendsRequestRPC (friends/request) sends a friend request. Request {"user_id"}, response
// {"state":"sent"|"friend"}; ResourceExhausted "rate_limited", NotFound, FailedPrecondition "blocked".
func FriendsRequestRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, goNK, err := rpcCaller(ctx, nk)
	if err != nil {
		return "", err
	}
	target, err := rpcTarget(payload, userID)
	if err != nil {
		return "", err
	}
	state, err := sendFriendRequest(ctx, RuntimeLoggerToZapLogger(logger), db, goNK, userID, target)
	switch {
	case errors.Is(err, errFriendRequestLimited):
		return "", runtime.NewError(err.Error(), StatusResourceExhausted)
	case errors.Is(err, errFriendRequestUnknown):
		return "", runtime.NewError(err.Error(), StatusNotFound)
	case errors.Is(err, errFriendRequestBlocked):
		return "", runtime.NewError(err.Error(), StatusFailedPrecondition)
	case err != nil:
		logger.WithFields(map[string]any{"uid": userID.String(), "error": err}).Error("Friend request failed")
		return "", runtime.NewError("friend request failed", StatusInternalError)
	}
	return rpcReply(map[string]string{"state": state})
}

// FriendsRecentRPC (friends/recent) lists the last players the caller shared a lobby or match with.
func FriendsRecentRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, _, err := rpcCaller(ctx, nk)
	if err != nil {
		return "", err
	}
	type player struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
		Where     string `json:"where"`
		State     string `json:"state"`
	}
	players := []player{}
	fail := func(err error) (string, error) {
		logger.WithFields(map[string]any{"uid": userID.String(), "error": err}).Error("Recent players not read")
		return "", runtime.NewError("recent players are unavailable", StatusInternalError)
	}
	list, err := readRecentlyMet(ctx, nk, userID.String())
	if err != nil {
		return fail(err)
	}
	ids := recentlyMetIDs(list.Users)
	blocked, err := blockedBetween(ctx, db, userID.String(), ids)
	if err != nil {
		return fail(err)
	}
	for _, u := range list.Users {
		if len(players) == friendsRecentShown {
			break
		}
		if blocked[u.UserID] {
			continue
		}
		where := u.Where
		if where == "" {
			where = friendWhereMatch
		}
		players = append(players, player{ID: u.UserID, Name: u.DisplayName, Where: where})
	}
	ids = ids[:0]
	for _, p := range players {
		ids = append(ids, p.ID)
	}
	edges, err := friendEdges(ctx, db, userID, ids)
	if err != nil {
		return fail(err)
	}
	avatars := map[string]string{}
	if len(ids) > 0 {
		rows, err := db.QueryContext(ctx, "SELECT id, COALESCE(avatar_url, '') FROM users WHERE id = ANY($1::UUID[])", ids)
		if err != nil {
			return fail(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var url string
			if err := rows.Scan(&id, &url); err != nil {
				return fail(err)
			}
			avatars[id.String()] = url
		}
		if err := rows.Err(); err != nil {
			return fail(err)
		}
	}
	for i := range players {
		players[i].State = friendRequestState(edges, players[i].ID)
		players[i].AvatarURL = avatars[players[i].ID]
	}
	return rpcReply(map[string]any{"players": players})
}

// FriendsPresenceRPC (friends/presence) says where the caller's friends who are in the game are:
// {"friends":[{"id","where":"menu|lobby|match"}]}.
func FriendsPresenceRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, goNK, err := rpcCaller(ctx, nk)
	if err != nil {
		return "", err
	}
	type friend struct {
		ID    string `json:"id"`
		Where string `json:"where"`
	}
	rows, err := db.QueryContext(ctx, "SELECT destination_id FROM user_edge WHERE source_id = $1 AND state = 0", userID)
	if err != nil {
		logger.WithFields(map[string]any{"uid": userID.String(), "error": err}).Error("Friends not read")
		return "", runtime.NewError("friends are unavailable", StatusInternalError)
	}
	defer rows.Close()
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return "", runtime.NewError("friends are unavailable", StatusInternalError)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", runtime.NewError("friends are unavailable", StatusInternalError)
	}
	p := &EvrPipeline{db: db, nk: goNK}
	friends := []friend{}
	for _, id := range ids {
		if len(gameLoginSessions(nk, goNK.sessionRegistry, id)) > 0 {
			friends = append(friends, friend{ID: id.String(), Where: friendWhere(p.userCurrentMatch(ctx, id))})
		}
	}
	return rpcReply(map[string]any{"friends": friends})
}

// friendPlayer is Discord's /friend: the reply for the player who used it.
func (d *DiscordAppBot) friendPlayer(ctx context.Context, logger runtime.Logger, userID, targetDiscordID string) string {
	mention := "<@" + targetDiscordID + ">"
	from := uuid.FromStringOrNil(userID)
	if from.IsNil() {
		return "Link your headset first, then you can add friends."
	}
	goNK, ok := d.nk.(*RuntimeGoNakamaModule)
	if !ok {
		return "Friend requests are not available right now."
	}
	id, err := GetUserIDByDiscordID(ctx, d.db, targetDiscordID)
	target := uuid.FromStringOrNil(id)
	if err != nil || target.IsNil() {
		return mention + " has not played here yet, so they cannot be added."
	}
	state, err := sendFriendRequest(ctx, RuntimeLoggerToZapLogger(logger), d.db, goNK, from, target)
	return friendCommandReply(mention, state, err)
}

func friendCommandReply(mention, state string, err error) string {
	switch {
	case err == nil && state == "friend":
		return "You and " + mention + " are friends."
	case err == nil:
		return "Friend request sent to " + mention + ". They can accept it in the game."
	case errors.Is(err, errFriendRequestLimited):
		return "You sent friend requests too quickly. Wait a moment and try again."
	case errors.Is(err, errFriendRequestSelf):
		return "You cannot add yourself."
	case errors.Is(err, errFriendRequestBlocked):
		return "You have blocked " + mention + ". Unblock them first."
	case errors.Is(err, errFriendRequestUnknown):
		return mention + " cannot be added."
	}
	return "The friend request could not be sent. Try again later."
}
