package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The friends page of EVR-Runtime: friend requests outside a match, the last players met, where friends
// are, and asking a friend for a party invite. The tests that need friendships run on the test database.

func freshAskLimits(t *testing.T) {
	t.Helper()
	friends, party, book := friendRequestLimiter, partyRequestLimiter, partyRequests
	friendRequestLimiter, partyRequestLimiter = newAskLimiter(friendRequestPerMinute), newAskLimiter(partyRequestPerMinute)
	partyRequests = &partyRequestBook{requests: map[uuid.UUID][]partyRequest{}}
	t.Cleanup(func() { friendRequestLimiter, partyRequestLimiter, partyRequests = friends, party, book })
}

func TestAskLimiter(t *testing.T) {
	l, now := newAskLimiter(3), time.Now()
	me, a := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	require.True(t, l.allow(me, a, now))
	require.False(t, l.allow(me, a, now.Add(10*time.Second)), "the same player again")
	require.True(t, l.allow(me, a, now.Add(31*time.Second)))
	later := now.Add(10 * time.Minute)
	for range 3 {
		require.True(t, l.allow(me, uuid.Must(uuid.NewV4()), later))
	}
	require.False(t, l.allow(me, uuid.Must(uuid.NewV4()), later), "too many in a minute")
	require.True(t, l.allow(a, me, later), "another player has their own limit")
}

func TestPartyRequestBook(t *testing.T) {
	b, now := &partyRequestBook{requests: map[uuid.UUID][]partyRequest{}}, time.Now()
	target, a, c := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	b.add(target, partyRequest{from: a, name: "a", at: now})
	b.add(target, partyRequest{from: c, name: "c", at: now.Add(time.Second)})
	b.add(target, partyRequest{from: a, name: "a", at: now.Add(2 * time.Second)})
	got := b.list(target, now.Add(3*time.Second))
	require.Len(t, got, 2, "asking again replaces the first")
	require.Equal(t, a, got[0].from, "newest first")
	require.True(t, b.take(target, a, now.Add(3*time.Second)))
	require.False(t, b.take(target, a, now.Add(3*time.Second)), "answered once")
	require.Empty(t, b.list(target, now.Add(partyRequestLife+time.Second)), "too old")
	require.False(t, b.take(target, c, now.Add(partyRequestLife+time.Second)))
	require.Empty(t, b.requests, "nothing is left behind")
}

func TestFriendWhere(t *testing.T) {
	require.Equal(t, "menu", friendWhere(nil))
	require.Equal(t, "lobby", friendWhere(&MatchLabel{Mode: evr.ModeSocialPublic}))
	require.Equal(t, "lobby", friendWhere(&MatchLabel{Mode: evr.ModeSocialPrivate}))
	require.Equal(t, "match", friendWhere(&MatchLabel{Mode: evr.ModeArenaPublic}))
	require.Equal(t, "match", friendWhere(&MatchLabel{Mode: evr.ModeCombatPrivate}))
}

func TestFriendCommandReply(t *testing.T) {
	require.Equal(t, "Friend request sent to <@5>. They can accept it in the game.", friendCommandReply("<@5>", "sent", nil))
	require.Equal(t, "You and <@5> are friends.", friendCommandReply("<@5>", "friend", nil))
	for _, err := range []error{errFriendRequestLimited, errFriendRequestSelf, errFriendRequestBlocked, errFriendRequestUnknown, errors.New("db down")} {
		msg := friendCommandReply("<@5>", "", err)
		require.NotEmpty(t, msg)
		require.NotContains(t, msg, "db down", "no internal text")
		require.NotContains(t, msg, "Friend request sent")
	}
}

// The runtime knows the message by this number (friend_requests.h kPartyRequestNotify).
func TestPartyRequestNotifySymbol(t *testing.T) {
	m := &evr.SNSPartyRequestNotify{AccountID: 77}
	require.EqualValues(t, uint64(0x31068d524e5ad0f5), m.Symbol())
	b, err := evr.Marshal(m)
	require.NoError(t, err)
	got, err := evr.ParsePacket(b)
	require.NoError(t, err)
	require.Equal(t, []evr.Message{m}, got)
}

// serviceTracker lists a service stream by its label too, as the real tracker does: the login presence is
// not the match presence.
type serviceTracker struct{ *partyStreamTracker }

func (t serviceTracker) ListByStream(stream PresenceStream, hidden, notHidden bool) []*Presence {
	if stream.Mode != StreamModeService {
		return t.partyStreamTracker.ListByStream(stream, hidden, notHidden)
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []*Presence
	for key, meta := range t.presences {
		if key.stream == stream {
			out = append(out, &Presence{ID: PresenceID{SessionID: key.sessionID, Node: "testnode"}, UserID: key.userID, Meta: *meta})
		}
	}
	return out
}

func newFriendsEnv(t *testing.T) *recentlyMetEnv {
	t.Helper()
	e := newRecentlyMetEnv(t)
	e.nk.tracker = serviceTracker{e.tablet.tracker}
	freshAskLimits(t)
	return e
}

func (e *recentlyMetEnv) call(rpc string, caller uuid.UUID, payload string) (map[string]any, error) {
	e.t.Helper()
	ctx := context.Background()
	if !caller.IsNil() {
		ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_USER_ID, caller.String())
	}
	logger := NewRuntimeGoLogger(loggerForTest(e.t))
	var out string
	var err error
	switch rpc {
	case "friends/request":
		out, err = FriendsRequestRPC(ctx, logger, e.db, e.nk, payload)
	case "friends/recent":
		out, err = FriendsRecentRPC(ctx, logger, e.db, e.nk, payload)
	case "friends/presence":
		out, err = FriendsPresenceRPC(ctx, logger, e.db, e.nk, payload)
	case "party/request":
		out, err = PartyRequestRPC(ctx, logger, e.db, e.nk, payload)
	case "party/requests":
		out, err = PartyRequestsRPC(ctx, logger, e.db, e.nk, payload)
	case "party/request/answer":
		out, err = PartyRequestAnswerRPC(ctx, logger, e.db, e.nk, payload)
	default:
		e.t.Fatalf("no such rpc %s", rpc)
	}
	if err != nil {
		return nil, err
	}
	doc := map[string]any{}
	require.NoError(e.t, json.Unmarshal([]byte(out), &doc))
	return doc, nil
}

func (e *recentlyMetEnv) refused(rpc string, caller uuid.UUID, payload, want string) {
	e.t.Helper()
	_, err := e.call(rpc, caller, payload)
	_, msg := rpcCode(e.t, err)
	require.Equal(e.t, want, msg)
}

// player is a logged-in game client of a registered user with a Discord id and a name.
func (e *recentlyMetEnv) player(name string, level int) (*sessionWS, string) {
	e.t.Helper()
	s := e.session(name, level)
	e.nextAcct++
	account := uuid.Must(uuid.NewV4()).String()[:8] // unique among the tests that share the database
	discordID := "9" + time.Now().Format("150405") + digits(account)
	_, err := e.db.Exec(`UPDATE users SET custom_id = $2, display_name = $3 WHERE id = $1`, s.userID, discordID, name)
	require.NoError(e.t, err)
	e.tablet.loggedIn(s)
	return s, discordID
}

func digits(s string) string {
	out := []byte(s)
	for i := range out {
		out[i] = '0' + out[i]%10
	}
	return string(out)
}

func ask(id uuid.UUID) string { return `{"user_id":"` + id.String() + `"}` }

func (e *recentlyMetEnv) friends(a, b uuid.UUID) {
	e.t.Helper()
	for _, p := range [][2]uuid.UUID{{a, b}, {b, a}} {
		_, err := e.db.Exec(`INSERT INTO user_edge (source_id, destination_id, state, position, update_time) VALUES ($1, $2, 0, $3, now())`, p[0], p[1], time.Now().UnixNano())
		require.NoError(e.t, err)
	}
}

func (e *recentlyMetEnv) inMatch(s *sessionWS, mode evr.Symbol) {
	e.t.Helper()
	id := MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"}
	e.matches.SetMatch(id, &MatchLabel{ID: id, Mode: mode})
	e.tablet.tracker.Track(context.Background(), s.id, PresenceStream{Mode: StreamModeService, Subject: s.userID, Label: StreamLabelMatchService}, s.userID, PresenceMeta{Status: id.String()})
}

func TestFriendsRequestRPC(t *testing.T) {
	e := newFriendsEnv(t)
	e.nk.router = &DummyMessageRouter{}
	a, _ := e.player("Asker", 1)
	b, bAccount := e.player("Asked", 1)
	blocker, _ := e.player("Blocker", 1)
	e.block(blocker.userID.String(), a.userID.String())

	out, err := e.call("friends/request", a.userID, ask(b.userID))
	require.NoError(t, err)
	require.Equal(t, "sent", out["state"])
	msgs := sentTo(t, b)
	require.Len(t, msgs, 1)
	require.IsType(t, &evr.SNSFriendInviteNotify{}, msgs[0])
	e.refused("friends/request", a.userID, ask(b.userID), "rate_limited")

	out, err = e.call("friends/request", b.userID, ask(a.userID)) // they ask back: friends
	require.NoError(t, err)
	require.Equal(t, "friend", out["state"])
	msgs = sentTo(t, a)
	require.Len(t, msgs, 1)
	accepted, ok := msgs[0].(*evr.SNSFriendAcceptNotify)
	require.True(t, ok)
	want, _ := discordAccountID(bAccount)
	require.Equal(t, want, accepted.FriendID)

	out, err = e.call("friends/request", a.userID, ask(blocker.userID))
	require.NoError(t, err)
	require.Equal(t, "sent", out["state"], "a block is not given away")
	require.Empty(t, sentTo(t, blocker))

	e.refused("friends/request", a.userID, ask(uuid.Must(uuid.NewV4())), "not_found")
	e.refused("friends/request", a.userID, ask(a.userID), "user_id of another player is required")
	e.refused("friends/request", a.userID, `nope`, "user_id is required")
	e.refused("friends/request", uuid.Nil, ask(a.userID), "unauthenticated")
}

// POST /v2/friend: a few accounts in one call, and the same limit as friends/request.
func TestAddFriendsAPIIsLimited(t *testing.T) {
	e := newFriendsEnv(t)
	// An hour, so that a slow database does not refill the limits.
	friendRequestLimiter = &askLimiter{all: newDeviceAuthRateLimiter(friendRequestPerMinute, time.Hour), same: newDeviceAuthRateLimiter(1, time.Hour)}
	s := &ApiServer{logger: zap.NewNop(), db: e.db, runtime: &Runtime{beforeReqFunctions: &RuntimeBeforeReqFunctions{}, afterReqFunctions: &RuntimeAfterReqFunctions{}},
		tracker: &LocalTracker{}, router: &DummyMessageRouter{}}
	me := e.user("Me")
	add := func(ids ...string) codes.Code {
		ctx := context.WithValue(context.Background(), ctxUserIDKey{}, uuid.FromStringOrNil(me.UserID))
		ctx = context.WithValue(ctx, ctxUsernameKey{}, "me")
		_, err := s.AddFriends(ctx, &api.AddFriendsRequest{Ids: ids})
		return status.Code(err)
	}
	asked := func() (n int) {
		require.NoError(t, e.db.QueryRow("SELECT COUNT(*) FROM user_edge WHERE source_id = $1 AND state = 1", me.UserID).Scan(&n))
		return n
	}
	ids := []string{}
	for range friendAddPerCall + 3 {
		ids = append(ids, e.user("Someone").UserID)
	}
	require.Equal(t, codes.InvalidArgument, add(ids[:friendAddPerCall+1]...), "too many in one call")
	require.Zero(t, asked(), "nobody was asked")

	require.Equal(t, codes.OK, add(ids[0], ids[0]), "the same account twice counts once")
	require.Equal(t, codes.ResourceExhausted, add(ids[0]), "the same player again")
	for _, id := range ids[1:friendRequestPerMinute] {
		require.Equal(t, codes.OK, add(id))
	}
	require.Equal(t, friendRequestPerMinute, asked())
	require.Equal(t, codes.ResourceExhausted, add(ids[friendRequestPerMinute]), "too many in a minute")
	require.Equal(t, friendRequestPerMinute, asked())

	other := e.user("Asker")
	require.NoError(t, AddFriends(context.Background(), zap.NewNop(), e.db, s.tracker, s.router, uuid.FromStringOrNil(other.UserID), "asker", []string{me.UserID}, ""))
	require.Equal(t, codes.OK, add(other.UserID), "accepting a request is not limited")
}

func TestFriendsRecentRPC(t *testing.T) {
	e := newFriendsEnv(t)
	me, _ := e.player("Me", 1)
	out, err := e.call("friends/recent", me.userID, "")
	require.NoError(t, err)
	require.Equal(t, []any{}, out["players"], "nobody met yet")

	met := []RecentlyMetUser{}
	for range 13 {
		u := e.user("Someone")
		u.Where = "lobby"
		met = append(met, u)
	}
	met[0].Where, met[1].Where = "match", ""
	_, err = storeRecentlyMet(context.Background(), e.nk, e.db, me.userID.String(), met)
	require.NoError(t, err)
	e.friends(me.userID, uuid.FromStringOrNil(met[0].UserID))
	e.block(met[2].UserID, me.userID.String())
	_, err = e.db.Exec(`UPDATE users SET avatar_url = 'https://cdn.example/a.png' WHERE id = $1`, met[1].UserID)
	require.NoError(t, err)

	out, err = e.call("friends/recent", me.userID, "")
	require.NoError(t, err)
	players := out["players"].([]any)
	require.Len(t, players, 10)
	first, second, third := players[0].(map[string]any), players[1].(map[string]any), players[2].(map[string]any)
	require.Equal(t, map[string]any{"id": met[0].UserID, "name": "Someone", "avatar_url": "", "where": "match", "state": "friend"}, first)
	require.Equal(t, "match", second["where"], "recorded before the place was kept")
	require.Equal(t, "https://cdn.example/a.png", second["avatar_url"])
	require.Equal(t, "none", second["state"])
	require.Equal(t, met[3].UserID, third["id"], "one who blocked me is left out")
	require.Equal(t, "lobby", third["where"])
}

func TestRecordRecentlyMetKeepsWhere(t *testing.T) {
	e := newFriendsEnv(t)
	l := e.leave(1)
	l.state.Mode = evr.ModeSocialPublic
	recordRecentlyMet(l.logger, e.nk, e.db, l.state, l.leaver.userID.String(), l.leaver.id.String())
	require.Eventually(t, func() bool { return l.logs.FilterMessage("Recently met recorded").Len() == 1 }, 10*time.Second, 20*time.Millisecond)
	list, err := readRecentlyMet(context.Background(), e.nk, l.leaver.userID.String())
	require.NoError(t, err)
	require.NotEmpty(t, list.Users)
	for _, u := range list.Users {
		require.Equal(t, "lobby", u.Where)
	}
}

func TestFriendsPresenceRPC(t *testing.T) {
	e := newFriendsEnv(t)
	me, _ := e.player("Me", 1)
	menu, _ := e.player("Menu", 1)
	lobby, _ := e.player("Lobby", 1)
	arena, _ := e.player("Arena", 0)
	stranger, _ := e.player("Stranger", 1)
	offline := e.session("Offline", 1)
	for _, f := range []*sessionWS{menu, lobby, arena, offline} {
		e.friends(me.userID, f.userID)
	}
	e.inMatch(lobby, evr.ModeSocialPublic)
	e.inMatch(arena, evr.ModeArenaPublic)
	e.inMatch(stranger, evr.ModeArenaPublic)
	out, err := e.call("friends/presence", me.userID, "")
	require.NoError(t, err)
	require.ElementsMatch(t, []any{
		map[string]any{"id": menu.userID.String(), "where": "menu"},
		map[string]any{"id": lobby.userID.String(), "where": "lobby"},
		map[string]any{"id": arena.userID.String(), "where": "match"},
	}, out["friends"])
}

func TestPartyRequestRPC(t *testing.T) {
	e := newFriendsEnv(t)
	asker, askerAccount := e.player("Asker", 1)
	friend, friendAccount := e.player("Friend", 1)

	e.refused("party/request", asker.userID, ask(friend.userID), "not_friends")
	e.friends(asker.userID, friend.userID)
	e.refused("party/request", asker.userID, ask(friend.userID), "target_in_menu")
	e.inMatch(friend, evr.ModeArenaPublic)

	out, err := e.call("party/request", asker.userID, ask(friend.userID))
	require.NoError(t, err)
	require.Equal(t, friendAccount, out["account_id"])
	from, _ := discordAccountID(askerAccount)
	require.Equal(t, []evr.Message{&evr.SNSPartyRequestNotify{AccountID: from}}, sentTo(t, friend))
	e.refused("party/request", asker.userID, ask(friend.userID), "rate_limited")

	out, err = e.call("party/requests", friend.userID, "{}")
	require.NoError(t, err)
	list := out["requests"].([]any)
	require.Len(t, list, 1)
	one := list[0].(map[string]any)
	require.Equal(t, asker.userID.String(), one["id"])
	require.Equal(t, "Asker", one["name"])
	require.NotEmpty(t, one["stamp"])

	_, err = e.call("party/request/answer", friend.userID, `{"user_id":"`+asker.userID.String()+`","accept":true}`)
	require.NoError(t, err)
	e.refused("party/request/answer", friend.userID, ask(asker.userID), "expired")
	out, err = e.call("party/requests", friend.userID, "")
	require.NoError(t, err)
	require.Empty(t, out["requests"])

	stock, _ := e.player("Stock", 0)
	offline := e.session("Offline", 1)
	e.friends(asker.userID, stock.userID)
	e.friends(asker.userID, offline.userID)
	e.refused("party/request", asker.userID, ask(stock.userID), "target_outdated")
	e.refused("party/request", asker.userID, ask(offline.userID), "target_offline")
	e.refused("party/request", offline.userID, ask(asker.userID), "not_in_game")
}

func TestPartyRequestRPCKnowsTheParties(t *testing.T) {
	e := newFriendsEnv(t)
	asker, _ := e.player("Asker", 1)
	friend, _ := e.player("Friend", 1)
	e.friends(asker.userID, friend.userID)
	e.inMatch(friend, evr.ModeArenaPublic)
	ph := e.tablet.tabletParty(90, friend, asker)
	e.refused("party/request", asker.userID, ask(friend.userID), "same_party")

	other, _ := e.player("Other", 1)
	e.friends(other.userID, friend.userID)
	ph.MaxSize = 2
	e.refused("party/request", other.userID, ask(friend.userID), "party_full")
}

// The tablet's own button: a request that still waits is answered "pending", and the other player hears of it
// again, once in friendRequestSamePlayer.
func TestSNSFriendInviteAskedAgainNotifiesAgain(t *testing.T) {
	e := newFriendsEnv(t)
	e.nk.router = &DummyMessageRouter{}
	a, _ := e.player("Asker", 1)
	b, bAccount := e.player("Asked", 1)
	target, _ := discordAccountID(bAccount)
	press := func() evr.Message {
		t.Helper()
		require.NoError(t, e.ep.snsFriendInviteRequest(a.Context(), loggerForTest(t), a, &evr.SNSFriendInviteRequest{TargetUserID: target}))
		msgs := sentTo(t, a)
		require.Len(t, msgs, 1)
		return msgs[0]
	}
	pending := func(m evr.Message) {
		t.Helper()
		refused, ok := m.(*evr.SNSFriendInviteFailure)
		require.True(t, ok)
		require.EqualValues(t, evr.FriendInviteErrorPending, refused.StatusCode)
	}

	require.IsType(t, &evr.SNSFriendInviteSuccess{}, press())
	require.Len(t, sentTo(t, b), 1)

	pending(press())
	msgs := sentTo(t, b)
	require.Len(t, msgs, 1, "asked again: told again")
	require.IsType(t, &evr.SNSFriendInviteNotify{}, msgs[0])

	pending(press())
	require.Empty(t, sentTo(t, b), "not at every press")
}
