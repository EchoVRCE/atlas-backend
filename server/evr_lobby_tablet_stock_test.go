package server

import (
	"context"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Stock game clients declare no social level at login. One that sends the game's SNS party requests
// reads party data from then on (SessionParameters.ReadsPartyData), so its tablet party matchmakes
// like a runtime client's and the game's own FollowParty moves it to the leader's lobby.

// spokeSNSParty records that the session's client sent an SNS party request, as ProcessRequest does
// before routing one (markSNSPartyClient).
func spokeSNSParty(t *testing.T, s *sessionWS) {
	t.Helper()
	markSNSPartyClient(s.Context(), zap.NewNop(), &evr.SNSPartyCreateRequest{})
	params, _ := LoadParams(s.Context())
	require.True(t, params.ReadsPartyData())
}

// A tablet party of stock clients that made it with SNS party requests matchmakes with it: the
// leader leads the lobby party and the member follows.
func TestTabletPartyOfStockClientsThatSentSNSPartyIsUsed(t *testing.T) {
	e := newTabletEnv(t)
	leader, member := e.session("leader", false), e.session("member", false)
	ph := e.tabletParty(90, leader, member)
	spokeSNSParty(t, leader)
	spokeSNSParty(t, member)

	require.True(t, e.ep.lobbyPartyApplies(leader, findParams("friends")))
	got, isLeader, err := e.ep.joinLobbyParty(loggerForTest(t), leader, findParams("friends"))
	require.NoError(t, err)
	require.Equal(t, ph.ID, got.ID())
	require.True(t, got.IsTablet())
	require.True(t, isLeader)

	_, memberIsLeader, err := e.ep.joinLobbyParty(loggerForTest(t), member, findParams("friends"))
	require.NoError(t, err)
	require.False(t, memberIsLeader)
	_, found := e.pr.(*LocalPartyRegistry).LookupGroupPartyID("friends")
	require.False(t, found, "the party group must not be joined for a usable tablet party")
}

// A party of a runtime client and a stock client that sent SNS party requests is usable, whichever of
// the two leads.
func TestTabletPartyMixingRuntimeAndStockIsUsed(t *testing.T) {
	for _, stockLeads := range []bool{false, true} {
		e := newTabletEnv(t)
		runtimeClient, stock := e.session("runtime", true), e.session("stock", false)
		spokeSNSParty(t, stock)
		members := []*sessionWS{runtimeClient, stock}
		if stockLeads {
			members = []*sessionWS{stock, runtimeClient}
		}
		e.tabletParty(91, members...)
		for _, s := range members {
			require.True(t, e.ep.lobbyPartyApplies(s, findParams("")), "stock leads: %v", stockLeads)
		}
		_, isLeader, err := e.ep.joinLobbyParty(loggerForTest(t), members[0], findParams(""))
		require.NoError(t, err)
		require.True(t, isLeader)
	}
}

// One member that never sent an SNS party request and declared nothing still makes the party unusable,
// as before: it would never be told where the leader goes.
func TestTabletPartyWithOneSilentStockMemberIsNotUsed(t *testing.T) {
	e := newTabletEnv(t)
	leader, spoke, silent := e.session("leader", false), e.session("spoke", false), e.session("silent", false)
	spokeSNSParty(t, leader)
	spokeSNSParty(t, spoke)
	e.tabletParty(92, leader, spoke, silent)
	require.False(t, e.ep.lobbyPartyApplies(leader, findParams("")))
}

// Every SNS party request ProcessRequest routes marks the client; other messages do not, including the
// SNS friend requests.
func TestMarkSNSPartyClientOnEverySNSPartyRequest(t *testing.T) {
	for _, group := range []map[string]evr.Message{userPartyActions, nonGroupPartyRequests} {
		for name, msg := range group {
			e := newTabletEnv(t)
			s := e.session("stock", false)
			require.True(t, isSNSPartyRequest(msg), name)
			markSNSPartyClient(s.Context(), zap.NewNop(), msg)
			params, _ := LoadParams(s.Context())
			require.True(t, params.ReadsPartyData(), "%s marks the client", name)
		}
	}
	for _, msg := range []evr.Message{&evr.LobbyFindSessionRequest{}, &evr.SNSFriendListRefreshRequest{}, &evr.SNSFriendListSubscribeRequest{}, &evr.LoginRequest{}} {
		e := newTabletEnv(t)
		s := e.session("stock", false)
		require.False(t, isSNSPartyRequest(msg))
		markSNSPartyClient(s.Context(), zap.NewNop(), msg)
		params, _ := LoadParams(s.Context())
		require.False(t, params.ReadsPartyData(), "%T must not mark the client", msg)
	}
}

// The mark logs once per session, and only for a client that declared no social level. A context with
// no parameters, and parameters made without the flag, are left alone.
func TestMarkSNSPartyClientLogsOnceForStockClients(t *testing.T) {
	e := newTabletEnv(t)
	stock, runtimeClient := e.session("stock", false), e.session("runtime", true)
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	for range 3 {
		markSNSPartyClient(stock.Context(), logger, &evr.SNSPartyJoinRequest{})
		markSNSPartyClient(runtimeClient.Context(), logger, &evr.SNSPartyJoinRequest{})
	}
	require.Equal(t, 1, logs.FilterMessageSnippet("without a declared social level").Len())

	markSNSPartyClient(context.Background(), logger, &evr.SNSPartyJoinRequest{}) // no parameters: no panic
	bare := &SessionParameters{}
	require.False(t, bare.markSNSPartyClient())
	require.False(t, bare.ReadsPartyData())
	var none *SessionParameters
	require.False(t, none.ReadsPartyData())
}

// A runtime client reads party data from its declared level alone, as before.
func TestReadsPartyDataFromTheDeclaredSocialLevel(t *testing.T) {
	for level, want := range map[int]bool{0: false, 1: true, 2: true} {
		params := &SessionParameters{loginPayload: &evr.LoginProfile{NevrSocial: level}}
		require.Equal(t, want, params.ReadsPartyData(), "nevr_social %d", level)
		params = &SessionParameters{loginPayload: &evr.LoginProfile{Runtime: &evr.EVRRuntime{Social: level}}}
		require.Equal(t, want, params.ReadsPartyData(), "evr_runtime.social %d", level)
	}
}

// The data relay counts a stock member that sent SNS party requests as a reader: it is sent the
// party's data (what FollowParty reads), and a stock member that never did is still sent none.
func TestPartyDataReachesAStockClientThatSentSNSParty(t *testing.T) {
	e := newTabletEnv(t)
	e.ep.snsPartyData = &MapOf[uuid.UUID, *snsPartyDataState]{}
	leader, spoke, silent := e.session("leader", true), e.session("spoke", false), e.session("silent", false)
	spokeSNSParty(t, spoke)
	ph := e.tabletParty(93, leader, spoke, silent)
	for _, s := range []*sessionWS{leader, spoke, silent} { // as snsPartyTrackAndJoin tracks each member
		e.tracker.Track(context.Background(), s.id, PresenceStream{Mode: StreamModeParty, Subject: ph.ID, Label: "testnode"}, s.userID, PresenceMeta{})
	}

	members, readers := e.ep.partyMembers(context.Background(), loggerForTest(t), ph.ID)
	require.True(t, readers)
	levels := map[uuid.UUID]int{}
	for _, m := range members {
		levels[m.session.ID()] = m.level
	}
	require.Equal(t, map[uuid.UUID]int{leader.id: 1, spoke.id: 1, silent.id: 0}, levels)

	sent := sendPartyData(loggerForTest(t), members, leader.id, &evr.SNSPartyDataNotify{PartyID: 93, Json: []byte(`{}`)})
	require.Equal(t, 1, sent, "only the stock member that spoke SNS party, the leader excluded")
}
