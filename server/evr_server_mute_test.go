package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// muteNK is an in-memory Nakama for server mutes: storage that replaces on write, a match-service
// presence per user, match labels, and the match presences a SignalGetPresences returns.
// No embedder defines these methods; the calls arrive through the interface.
type muteNK struct {
	runtime.NakamaModule
	storage   map[string]*api.StorageObject
	inMatch   map[string]MatchID // user id -> the match they are in
	labels    map[MatchID]*MatchLabel
	presences map[MatchID]map[string]*EvrMatchPresence
}

func newMuteNK() *muteNK {
	return &muteNK{storage: map[string]*api.StorageObject{}, inMatch: map[string]MatchID{}, labels: map[MatchID]*MatchLabel{}, presences: map[MatchID]map[string]*EvrMatchPresence{}}
}

func (m *muteNK) StorageRead(ctx context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	var out []*api.StorageObject
	for _, r := range reads {
		if o, ok := m.storage[r.UserID+"/"+r.Collection+"/"+r.Key]; ok {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *muteNK) StorageWrite(ctx context.Context, writes []*runtime.StorageWrite) ([]*api.StorageObjectAck, error) {
	acks := make([]*api.StorageObjectAck, 0, len(writes))
	for _, w := range writes {
		m.storage[w.UserID+"/"+w.Collection+"/"+w.Key] = &api.StorageObject{Collection: w.Collection, Key: w.Key, UserId: w.UserID, Value: w.Value, Version: "1", PermissionRead: int32(w.PermissionRead), PermissionWrite: int32(w.PermissionWrite)}
		acks = append(acks, &api.StorageObjectAck{Collection: w.Collection, Key: w.Key, UserId: w.UserID, Version: "1"})
	}
	return acks, nil
}

func (m *muteNK) MultiUpdate(ctx context.Context, _ []*runtime.AccountUpdate, writes []*runtime.StorageWrite, _ []*runtime.StorageDelete, _ []*runtime.WalletUpdate, _ bool) ([]*api.StorageObjectAck, []*runtime.WalletUpdateResult, error) {
	acks, err := m.StorageWrite(ctx, writes)
	return acks, nil, err
}

func (m *muteNK) StreamUserList(mode uint8, subject, subcontext, label string, includeHidden, includeNotHidden bool) ([]runtime.Presence, error) {
	if mode != StreamModeService || label != StreamLabelMatchService {
		return nil, nil
	}
	matchID, ok := m.inMatch[subject]
	if !ok {
		return nil, nil
	}
	return []runtime.Presence{&Presence{ID: PresenceID{SessionID: uuid.Must(uuid.NewV4())}, UserID: uuid.FromStringOrNil(subject), Meta: PresenceMeta{Status: matchID.String()}}}, nil
}

func (m *muteNK) MatchGet(ctx context.Context, id string) (*api.Match, error) {
	l, ok := m.labels[MatchIDFromStringOrNil(id)]
	if !ok {
		return nil, nil
	}
	b, _ := json.Marshal(l)
	return &api.Match{MatchId: id, Label: wrapperspb.String(string(b))}, nil
}

func (m *muteNK) MatchSignal(ctx context.Context, id string, data string) (string, error) {
	b, _ := json.Marshal(m.presences[MatchIDFromStringOrNil(id)])
	out, _ := json.Marshal(SignalResponse{Success: true, Payload: string(b)})
	return string(out), nil
}

// muteEnv is a guild match on a game server, with the server's session captured.
type muteEnv struct {
	*tabletEnv
	nk      *muteNK
	server  *sessionWS
	groupID uuid.UUID
	matchID MatchID
	label   *MatchLabel
}

func newMuteEnv(t *testing.T, features []string, lobbyType LobbyType) *muteEnv {
	e := &muteEnv{tabletEnv: newTabletEnv(t), nk: newMuteNK(), groupID: uuid.Must(uuid.NewV4())}
	e.server = e.session("gameserver", false)
	e.matchID = MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"}
	e.label = &MatchLabel{ID: e.matchID, GroupID: &e.groupID, LobbyType: lobbyType, Mode: evr.ModeArenaPublic, GameServer: &GameServerPresence{SessionID: e.server.id, Features: features}}
	e.nk.labels[e.matchID] = e.label
	e.nk.presences[e.matchID] = map[string]*EvrMatchPresence{}
	return e
}

// join puts a user in the match with a fresh entrant id, and returns it.
func (e *muteEnv) join(userID string) uuid.UUID {
	entrant := uuid.Must(uuid.NewV4())
	e.nk.inMatch[userID] = e.matchID
	e.nk.presences[e.matchID][entrant.String()] = &EvrMatchPresence{UserID: uuid.FromStringOrNil(userID), EntrantID: entrant}
	e.label.Players = append(e.label.Players, PlayerInfo{UserID: userID, DisplayName: "player-" + userID[:4], EvrID: evr.EvrId{PlatformCode: evr.DSC, AccountId: 7}})
	return entrant
}

func (e *muteEnv) mute(target string, d time.Duration, allowPrivate bool) *serverMuteOutcome {
	e.t.Helper()
	out, err := issueServerMute(context.Background(), zap.NewNop(), e.nk, e.sessions, target, e.groupID.String(), "issuer-uid", "issuer-discord", d, "being loud", allowPrivate)
	require.NoError(e.t, err)
	return out
}

func newUserID() string { return uuid.Must(uuid.NewV4()).String() }

func TestServerMuteJournalAddLiftActive(t *testing.T) {
	now := time.Now()
	g1, g2 := "g1", "g2"
	j := NewServerMuteJournal("u")
	require.Nil(t, j.Active(g1, now))

	first := j.Add(g1, "mod", "d", "r", time.Hour, false, now)
	require.Equal(t, first.ID, j.Active(g1, now).ID)
	require.Nil(t, j.Active(g2, now), "a mute is per guild")
	require.Nil(t, j.Active(g1, now.Add(2*time.Hour)), "a mute expires")

	second := j.Add(g1, "mod", "d", "r", 10*time.Minute, true, now)
	require.Equal(t, second.ID, j.Active(g1, now).ID, "the latest mute replaces the one before")
	require.False(t, j.Records[0].LiftedAt.IsZero())

	j.Add(g2, "mod", "d", "r", time.Hour, false, now)
	require.Equal(t, 1, j.Lift(g1, "mod2", now))
	require.Nil(t, j.Active(g1, now))
	require.NotNil(t, j.Active(g2, now), "a lift is per guild")
	require.Equal(t, 0, j.Lift(g1, "mod2", now))

	for range serverMuteRecordsKept + 5 {
		j.Add(g2, "mod", "d", "r", time.Hour, false, now)
	}
	require.Len(t, j.Records, serverMuteRecordsKept)
	require.NotNil(t, j.Active(g2, now))
}

func TestServerMuteAppliesInPrivateMatchesUnlessAllowed(t *testing.T) {
	public, private := &MatchLabel{LobbyType: PublicLobby}, &MatchLabel{LobbyType: PrivateLobby}
	strict, lenient := &ServerMuteRecord{}, &ServerMuteRecord{AllowPrivate: true}
	require.True(t, strict.AppliesIn(public))
	require.True(t, strict.AppliesIn(private))
	require.True(t, lenient.AppliesIn(public))
	require.False(t, lenient.AppliesIn(private))
	var none *ServerMuteRecord
	require.False(t, none.AppliesIn(public))
}

func TestParseServerMuteDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"0": 0, "30m": 30 * time.Minute, "2h": 2 * time.Hour, "3d": 72 * time.Hour, "30d": ServerMuteMaxDuration} {
		got, err := parseServerMuteDuration(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "  ", "31d", "5w", "soon"} {
		_, err := parseServerMuteDuration(in)
		require.Error(t, err, in)
	}
}

// The message round-trips through the EVR codec as null-terminated JSON with string entrant ids,
// which is what the Rust server reads.
func TestGameServerMuteEntrantsWire(t *testing.T) {
	id := uuid.Must(uuid.NewV4())
	b, err := evr.Marshal(evr.NewGameServerMuteEntrants(true, id))
	require.NoError(t, err)
	require.Contains(t, string(b), `{"entrant_ids":["`+id.String()+`"],"muted":true}`+"\x00")
	msgs, err := evr.ParsePacket(b)
	require.NoError(t, err)
	require.Equal(t, []evr.Message{&evr.GameServerMuteEntrants{EntrantIDs: []uuid.UUID{id}, Muted: true}}, msgs)
	require.EqualValues(t, 0x7777777777770C00, (&evr.GameServerMuteEntrants{}).Symbol())
}

// /mute-player on a player in a Rust server's match mutes them there now, and is saved; "0" unmutes
// them and lifts it.
func TestServerMuteAppliesLiveAndIsSaved(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureSaveLoadout, GameServerFeatureServerMute}, PublicLobby)
	target := newUserID()
	entrant := e.join(target)

	out := e.mute(target, time.Hour, false)
	require.NotNil(t, out.Record)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(true, entrant)}, sentTo(t, e.server))
	require.Equal(t, "Applied to the match they are in now.", out.liveSummary())

	obj := e.nk.storage[target+"/"+StorageCollectionServerMutes+"/"+StorageKeyServerMutes]
	require.NotNil(t, obj, "the mute is saved")
	require.EqualValues(t, runtime.STORAGE_PERMISSION_NO_READ, obj.PermissionRead, "the journal is private")
	j, err := LoadServerMuteJournal(context.Background(), e.nk, target)
	require.NoError(t, err)
	require.NotNil(t, j.Active(e.groupID.String(), time.Now()))

	out = e.mute(target, 0, false)
	require.Equal(t, 1, out.Lifted)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(false, entrant)}, sentTo(t, e.server))
	j, _ = LoadServerMuteJournal(context.Background(), e.nk, target)
	require.Nil(t, j.Active(e.groupID.String(), time.Now()))
}

// A server that did not register server_mute is never sent the message, and another guild's match
// is not touched by this guild's mute.
func TestServerMuteSkipsStockServersAndOtherGuilds(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureSaveLoadout}, PublicLobby)
	target := newUserID()
	e.join(target)
	out := e.mute(target, time.Hour, false)
	require.Empty(t, sentTo(t, e.server))
	require.Contains(t, out.liveSummary(), "cannot mute voice")

	other := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	other.join(target)
	// The mute is issued in a different guild than the match's.
	out, err := issueServerMute(context.Background(), zap.NewNop(), other.nk, other.sessions, target, uuid.Must(uuid.NewV4()).String(), "issuer-uid", "issuer-discord", time.Hour, "", false)
	require.NoError(t, err)
	require.Empty(t, sentTo(t, other.server), "guild isolation: another guild's match is left alone")
	require.Contains(t, out.liveSummary(), "not in one of this guild's matches")
}

// allow_private: the player in a private match is unmuted there (the server is told so), and muted
// again on joining a public one.
func TestServerMuteAllowPrivate(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PrivateLobby)
	target := newUserID()
	entrant := e.join(target)
	e.mute(target, time.Hour, true)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(false, entrant)}, sentTo(t, e.server))

	r, err := activeServerMute(context.Background(), e.nk, target, e.label)
	require.NoError(t, err)
	require.Nil(t, r)
	public := *e.label
	public.LobbyType = PublicLobby
	r, err = activeServerMute(context.Background(), e.nk, target, &public)
	require.NoError(t, err)
	require.NotNil(t, r)
}

// On join, the server is sent one mute for the accepted entrants whose mute applies, and nothing
// when none does.
func TestMuteEntrantsOnJoin(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	muted, free := newUserID(), newUserID()
	e.mute(muted, time.Hour, false) // not in a match yet: nothing live
	require.Empty(t, sentTo(t, e.server))

	mutedEntrant, freeEntrant := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	joined := []serverMuteEntrant{{EntrantID: mutedEntrant, UserID: muted}, {EntrantID: freeEntrant, UserID: free}}
	muteEntrantsOnJoin(context.Background(), zap.NewNop(), e.nk, e.sessions, e.label, joined)
	require.Equal(t, []evr.Message{evr.NewGameServerMuteEntrants(true, mutedEntrant)}, sentTo(t, e.server))

	muteEntrantsOnJoin(context.Background(), zap.NewNop(), e.nk, e.sessions, e.label, joined[1:])
	require.Empty(t, sentTo(t, e.server))

	stock := *e.label
	stock.GameServer = &GameServerPresence{SessionID: e.server.id}
	muteEntrantsOnJoin(context.Background(), zap.NewNop(), e.nk, e.sessions, &stock, joined)
	require.Empty(t, sentTo(t, e.server), "a stock server is never sent the message")
}

// mute/match lists the server-muted players in the caller's match for the red icon.
func TestServerMuteMatchRPC(t *testing.T) {
	e := newMuteEnv(t, []string{GameServerFeatureServerMute}, PublicLobby)
	caller, muted := newUserID(), newUserID()
	e.join(caller)
	e.join(muted)
	e.mute(muted, time.Hour, false)

	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, caller)
	out, err := ServerMuteMatchRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), nil, e.nk, "")
	require.NoError(t, err)
	var resp ServerMuteMatchResponse
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	require.True(t, resp.Enforced)
	require.Equal(t, e.matchID.String(), resp.MatchID)
	require.Len(t, resp.Muted, 1)
	require.Equal(t, muted, resp.Muted[0].UserID)
	require.Equal(t, "player-"+muted[:4], resp.Muted[0].DisplayName)

	ctx = context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, newUserID())
	out, err = ServerMuteMatchRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), nil, e.nk, "")
	require.NoError(t, err)
	require.JSONEq(t, `{"enforced":false,"muted":[]}`, out, "a caller in no match gets an empty list")

	_, err = ServerMuteMatchRPC(context.Background(), NewRuntimeGoLogger(loggerForTest(t)), nil, e.nk, "")
	code, _ := rpcCode(t, err)
	require.Equal(t, StatusUnauthenticated, code)
}
