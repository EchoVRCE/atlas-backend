package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

func uuidFromString(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.FromString(s)
	require.NoError(t, err)
	return id
}

// linkedLogin is one login of an account: from where, with which headset, on which machine.
type linkedLogin struct {
	address, serial string
	xpid            uint64
	system          evr.SystemInfo
}

func linkedHistory(userID string, logins ...linkedLogin) *LoginHistory {
	h := NewLoginHistory(userID)
	for _, l := range logins {
		h.Update(evr.EvrId{PlatformCode: evr.OVR, AccountId: l.xpid}, l.address, &evr.LoginProfile{HMDSerialNumber: l.serial, SystemInfo: l.system}, false)
	}
	return h
}

// headsetModels are the headset models that many players have, as the service knows them by default.
var headsetModels = CGNATSettings{CommodityProfilePrefixes: []string{"Meta Quest 2::", "Meta Quest 3::", "Meta Quest 3S::"}}

// Two accounts that have only internet addresses in common are told from two that share a headset, a machine or a platform
// account. What they have in common is found as a login finds it.
func TestLinkedByAddressOnly(t *testing.T) {
	withDetector(t, headsetModels)
	quest := evr.SystemInfo{HeadsetType: "Meta Quest 3", NetworkType: "WIFI", CPUModel: "Unknown", NumPhysicalCores: 3, NumLogicalCores: 8}
	machine := evr.SystemInfo{HeadsetType: "Oculus Rift S", NetworkType: "Ethernet", VideoCard: "Example GPU 1", CPUModel: "Example CPU 1", NumPhysicalCores: 8, NumLogicalCores: 16, MemoryTotal: 32}
	const address, address6 = "198.51.100.7", "2001:db8::7"

	for _, tt := range []struct {
		name string
		a, b linkedLogin
		want bool
	}{
		{"an address", linkedLogin{address, "SERIAL-A", 11, evr.SystemInfo{}}, linkedLogin{address, "SERIAL-B", 12, evr.SystemInfo{}}, true},
		{"an IPv6 address", linkedLogin{address6, "SERIAL-A", 11, evr.SystemInfo{}}, linkedLogin{address6, "SERIAL-B", 12, evr.SystemInfo{}}, true},
		{"an address, and a headset of the same model", linkedLogin{address, "SERIAL-A", 11, quest}, linkedLogin{address, "SERIAL-B", 12, quest}, true},
		{"an address and a headset", linkedLogin{address, "SERIAL-A", 11, quest}, linkedLogin{address, "SERIAL-A", 12, quest}, false},
		{"an address and a platform account", linkedLogin{address, "SERIAL-A", 11, quest}, linkedLogin{address, "SERIAL-B", 11, quest}, false},
		{"an address and a machine", linkedLogin{address, "SERIAL-A", 11, machine}, linkedLogin{address, "SERIAL-B", 12, machine}, false},
		{"a headset", linkedLogin{address, "SERIAL-A", 11, quest}, linkedLogin{address6, "SERIAL-A", 12, quest}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			history := linkedHistory("a", tt.a)
			matches := loginHistoryCompare(history, linkedHistory("b", tt.b))
			require.Len(t, matches, 1)
			history.AlternateMatches = map[string][]*AlternateSearchMatch{"b": matches}
			require.Equal(t, tt.want, slices.Contains(addressOnlyAlts(history, []string{"b"}), "b"))
		})
	}

	// Links as they may be stored.
	stored := func(items ...string) []*AlternateSearchMatch {
		return []*AlternateSearchMatch{{OtherUserID: "b", Items: items}}
	}
	require.True(t, linkedByAddressOnly(stored("198.51.100.0/24")), "a range of addresses")
	require.True(t, linkedByAddressOnly(append(stored(address), stored(address6)...)), "one match for each address")
	require.True(t, linkedByAddressOnly(stored(address, "Meta Quest 3::WIFI::::Unknown::3::8::0::0")))
	require.False(t, linkedByAddressOnly(append(stored(address), stored("SERIAL-A")...)))
	require.False(t, linkedByAddressOnly(stored()), "nothing says that it is by address")
	require.False(t, linkedByAddressOnly(nil), "nothing says that it is by address")
}

// linkedGate is a guild that rejects the alternates of suspended players, and a player with two linked accounts: one with
// whom only an address is shared, and one with the same headset.
type linkedGate struct {
	nk                        *seatTestNK
	guild, source             string
	player, household, device string
	registry                  *GuildGroupRegistry
	session                   *seatTestSession
	logs                      *observer.ObservedLogs
	logger                    *zap.Logger
}

func newLinkedGate(guildRejects bool) *linkedGate {
	g := &linkedGate{nk: newSeatTestNK(), guild: newUserID(), source: newUserID(), player: newUserID(), household: newUserID(), device: newUserID()}
	g.registry = seatTestGuildGroupRegistry(map[string]*GuildGroup{g.guild: seatTestGuildGroup(g.guild, "Guild", guildRejects)})
	inheritance := map[string][]string{g.source: {g.guild}}
	g.registry.inheritanceMap.Store(&inheritance)
	g.session = newSeatTestSession(uuid.FromStringOrNil(g.player), []string{g.household, g.device, g.player})
	params, _ := LoadParams(g.session.ctx)
	params.addressOnlyAltIDs = []string{g.household}
	core, logs := observer.New(zapcore.InfoLevel)
	g.logs, g.logger = logs, zap.New(core)
	return g
}

// refusal is what the player reads, or "" when the seat lets them in.
func (g *linkedGate) refusal(t *testing.T) string {
	t.Helper()
	err := enforceJoinSuspension(context.Background(), g.logger, g.nk, g.registry, makeLabel(g.guild, evr.ModeArenaPublic), g.session)
	if err == nil {
		return ""
	}
	lobbyErr, ok := err.(LobbyError)
	require.True(t, ok)
	require.Equal(t, KickedFromLobbyGroup, lobbyErr.Code())
	return lobbyErr.Message()
}

const linkedOwnNotice, linkedOtherNotice = "own notice", "the other's notice"

// An account with whom the player shares only internet addresses keeps nobody out by its suspension, and hides no suspension
// that does.
func TestLinkedAccount_ByAddressOnlyRefusesNobody(t *testing.T) {
	day := 24 * time.Hour
	for _, tt := range []struct {
		name                   string
		own, household, device time.Duration // until the end of the suspension, if any
		want                   string        // in the message; "" when let in
	}{
		{"household", 0, 3 * day, 0, ""},
		{"household, and the player's own that ends sooner", day, 3 * day, 0, linkedOwnNotice},
		{"household, and a shared headset's that ends sooner", 0, 3 * day, day, "linked to yours"},
		{"household that ends sooner, and a shared headset's", 0, day, 3 * day, "linked to yours"},
		{"a shared headset's", 0, 0, day, "linked to yours"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newLinkedGate(true)
			for userID, left := range map[string]time.Duration{g.player: tt.own, g.household: tt.household, g.device: tt.device} {
				if notice := linkedOtherNotice; left > 0 {
					if userID == g.player {
						notice = linkedOwnNotice
					}
					writeSuspension(t, g.nk, userID, g.guild, time.Now().Add(left), notice)
				}
			}
			got := g.refusal(t)
			if tt.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, tt.want)
		})
	}
}

// The same from what a login finds in the login histories to the answer of the seat.
func TestLinkedAccount_FromTheLoginHistoryToTheSeat(t *testing.T) {
	detector := withDetector(t, headsetModels)
	const address = "198.51.100.7"
	for _, tt := range []struct {
		name, serial string // of the other account's headset
		want         string
	}{
		{"only the address", "SERIAL-B", ""},
		{"the headset too", "SERIAL-A", linkedAccountSuspensionMessage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newLinkedGate(true)
			other := newUserID()
			writeSuspension(t, g.nk, other, g.guild, time.Now().Add(time.Hour), linkedOtherNotice)
			history := linkedHistory(g.player, linkedLogin{address, "SERIAL-A", 11, evr.SystemInfo{}})
			history.AlternateMatches = map[string][]*AlternateSearchMatch{
				other: loginHistoryCompare(history, linkedHistory(other, linkedLogin{address, tt.serial, 12, evr.SystemInfo{}}))}

			params, _ := LoadParams(g.session.ctx)
			altIDs, _ := history.AlternateIDs()
			params.setEnforcementUserIDs(g.player, history, altIDs, detector)
			require.ElementsMatch(t, []string{g.player, other}, params.enforcementUserIDs, "a link by address is still known, for the guild to be told")
			require.Equal(t, tt.want, g.refusal(t))
		})
	}
}

// The guild is still told of a linked account that is suspended and was let pass.
func TestLinkedAccount_TheGuildIsToldWhoWasLetPass(t *testing.T) {
	decide := func(g *linkedGate) (refusing, allowed string) {
		journals, err := EnforcementJournalsLoad(context.Background(), g.nk, []string{g.player, g.household, g.device})
		require.NoError(t, err)
		params, _ := LoadParams(g.session.ctx)
		r, a, err := joinSuspension(g.player, g.guild, evr.ModeArenaPublic, journals, params, g.registry.Get(g.guild), g.registry)
		require.NoError(t, err)
		return r.UserID, a.UserID
	}
	suspend := func(g *linkedGate, userID string, left time.Duration) {
		writeSuspension(t, g.nk, userID, g.guild, time.Now().Add(left), linkedOtherNotice)
	}

	g := newLinkedGate(true)
	suspend(g, g.household, 2*time.Hour)
	refusing, allowed := decide(g)
	require.Empty(t, refusing)
	require.Equal(t, g.household, allowed, "an address-only link, in a guild that rejects alternates")

	suspend(g, g.device, time.Hour)
	refusing, allowed = decide(g)
	require.Equal(t, g.device, refusing)
	require.Empty(t, allowed, "nobody was let pass")

	g = newLinkedGate(false)
	suspend(g, g.device, 2*time.Hour)
	suspend(g, g.player, time.Hour)
	refusing, allowed = decide(g)
	require.Equal(t, g.player, refusing)
	require.Equal(t, g.device, allowed, "a guild that does not reject alternates is told as before")
	withIgnoreSuspensionsOfAltAccounts(g.session)
	refusing, allowed = decide(g)
	require.Equal(t, g.player, refusing)
	require.Empty(t, allowed, "nor is it told of a player who is exempt, as before")
}

// It is told of an address-only link once in a session, with each account in its own place.
func TestLinkedAccount_TheGuildIsToldOnceOfAnAddressOnlyLink(t *testing.T) {
	first, second := &SessionParameters{}, &SessionParameters{}
	require.True(t, first.firstAddressOnlyAlt("guild-1"))
	require.False(t, first.firstAddressOnlyAlt("guild-1"))
	require.True(t, first.firstAddressOnlyAlt("guild-2"))
	require.True(t, second.firstAddressOnlyAlt("guild-1"))

	suspended := newUserID()
	ids := &MapOf[string, string]{}
	ids.Store(suspended, "3002")
	message := addressOnlyAltAuditMessage("3001", "joiner", "suspended", GuildEnforcementRecord{UserID: suspended, UserNoticeText: linkedOtherNotice, Expiry: time.Unix(1900000000, 0)})
	require.Equal(t, "Allowed <@3001> (joiner), linked by internet address only to the suspended <@3002> (suspended): `the other's notice` (expires <t:1900000000:R>)",
		(&DiscordIntegrator{idcache: ids}).ReplaceMentions(message))
}

// What a session keeps can be compared field by field, as TestEverythingALoginWritesIsUndone does with a database. A field of
// a type that Go cannot compare would panic there.
func TestLinkedAccount_WhatASessionKeepsCanBeCompared(t *testing.T) {
	params := &SessionParameters{}
	session := &sessionWS{logger: zap.NewNop(), username: atomic.NewString("player"),
		ctx: context.WithValue(context.Background(), ctxSessionParametersKey{}, atomic.NewPointer(params))}
	changed := func(before map[string]any) (fields []string) {
		for field, value := range onSocket(session) {
			if value != before[field] {
				fields = append(fields, field)
			}
		}
		return fields
	}

	before := onSocket(session)
	require.Contains(t, before, "addressOnlyAltIDs", "the session's parameters are among what is compared")
	require.NotPanics(t, func() { require.Empty(t, changed(before)) })
	require.True(t, params.firstAddressOnlyAlt("guild-1"))
	require.NotPanics(t, func() { require.Equal(t, []string{"addressOnlyAltTold"}, changed(before)) })
}

// A player who is kept out by another account's suspension reads that, and nothing about the other account. A player's own
// suspension, in this guild or inherited, reads as it always did. The log tells the three apart, at a level that is kept.
func TestLinkedAccount_TheRefusalSaysWhoseSuspensionItIs(t *testing.T) {
	own := linkedOwnNotice + " [exp: 1d]"
	for _, tt := range []struct {
		name, message, kind string
		suspend             func(*linkedGate) (userID, groupID, notice string)
	}{
		{"own", own, "own", func(g *linkedGate) (string, string, string) { return g.player, g.guild, linkedOwnNotice }},
		{"inherited", own, "inherited", func(g *linkedGate) (string, string, string) { return g.player, g.source, linkedOwnNotice }},
		{"linked", linkedAccountSuspensionMessage, "linked_account", func(g *linkedGate) (string, string, string) { return g.device, g.guild, linkedOtherNotice }},
		{"linked and inherited", linkedAccountSuspensionMessage, "linked_account", func(g *linkedGate) (string, string, string) { return g.device, g.source, linkedOtherNotice }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newLinkedGate(true)
			userID, groupID, notice := tt.suspend(g)
			writeSuspension(t, g.nk, userID, groupID, time.Now().Add(24*time.Hour+30*time.Second), notice)
			require.Equal(t, tt.message, g.refusal(t))

			require.Equal(t, 1, g.logs.Len())
			entry := g.logs.All()[0]
			require.GreaterOrEqual(t, entry.Level, zapcore.InfoLevel)
			require.Equal(t, map[string]any{"uid": g.player, "gid": g.guild, "mode": evr.ModeArenaPublic.String(),
				"is_alt": tt.kind == "linked_account", "reason_kind": tt.kind}, entry.ContextMap())
		})
	}
	require.LessOrEqual(t, len(linkedAccountSuspensionMessage), 64, "as long as the other suspension messages may be")
	require.Contains(t, linkedAccountSuspensionMessage, "linked to yours is suspended")
	require.Contains(t, linkedAccountSuspensionMessage, "moderator")
}

// disabledAltNK has one other account, which is disabled. Its Discord keeps the messages.
type disabledAltNK struct {
	*occTestNakamaModule
	other string
	mu    sync.Mutex
	sent  []string
}

func (n *disabledAltNK) StorageIndexList(context.Context, string, string, string, int, []string, string) (*api.StorageObjects, string, error) {
	return &api.StorageObjects{Objects: []*api.StorageObject{{UserId: n.other}}}, "", nil
}

func (n *disabledAltNK) AccountsGetId(_ context.Context, userIDs []string) ([]*api.Account, error) {
	accounts := make([]*api.Account, 0, len(userIDs))
	for _, id := range userIDs {
		a := &api.Account{User: &api.User{Id: id, Username: "user"}}
		if id == n.other {
			a.DisableTime = timestamppb.Now()
		}
		accounts = append(accounts, a)
	}
	return accounts, nil
}

func (n *disabledAltNK) StreamUserList(uint8, string, string, string, bool, bool) ([]runtime.Presence, error) {
	return nil, nil
}

func (n *disabledAltNK) RoundTrip(r *http.Request) (*http.Response, error) {
	var m discordgo.MessageSend
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, m.Content)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func (n *disabledAltNK) kicks() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.sent)
}

// With the setting that disconnects the players who have a disabled alternate, a login announces that. It does not for an
// account with whom only an address is shared.
func TestLinkedAccount_DisabledAccountByAddressOnlyDisconnectsNobody(t *testing.T) {
	withDetector(t, headsetModels)
	withServiceSettings(t, &ServiceSettingsData{KickPlayersWithDisabledAlternates: true, ServiceAuditChannelID: "service-audit"})
	login := func(t *testing.T, otherSerial string) *disabledAltNK {
		const address = "198.51.100.7"
		player := newUserID()
		nk := &disabledAltNK{occTestNakamaModule: newOCCTestNakamaModule(), other: newUserID()}
		require.NoError(t, StorableWrite(context.Background(), nk, nk.other, linkedHistory(nk.other, linkedLogin{address, otherSerial, 12, evr.SystemInfo{}})))
		dg, err := discordgo.New("Bot test")
		require.NoError(t, err)
		dg.Client = &http.Client{Transport: nk}
		event := NewUserAuthenticatedEvent(player, evr.EvrId{PlatformCode: evr.OVR, AccountId: 11}, address, &evr.LoginProfile{HMDSerialNumber: "SERIAL-A"}, false)
		require.NoError(t, event.Process(context.Background(), NewRuntimeGoLogger(zap.NewNop()), &EventDispatcher{nk: nk, dg: dg}))

		history := NewLoginHistory(player)
		require.NoError(t, StorableRead(context.Background(), nk, player, history, false))
		require.Contains(t, history.AlternateMatches, nk.other, "the link is found and kept, for moderators to see")
		return nk
	}

	shared := login(t, "SERIAL-A")
	require.Eventually(t, func() bool { return shared.kicks() == 1 }, 5*time.Second, 5*time.Millisecond, "the same headset")
	household := login(t, "SERIAL-B")
	require.Never(t, func() bool { return household.kicks() > 0 }, 300*time.Millisecond, 10*time.Millisecond, "only the address")
}
