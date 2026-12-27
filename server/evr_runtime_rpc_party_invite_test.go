package server

import (
	"context"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// inviteEnv is a tablet env whose sessions are logged-in game clients (a login service presence).
func newInviteEnv(t *testing.T) *tabletEnv {
	e := newTabletEnv(t)
	e.ep.snsPartyInvites = &MapOf[uuid.UUID, *snsPartyInviteList]{}
	return e
}

func (e *tabletEnv) loggedIn(s *sessionWS) {
	e.tracker.Track(context.Background(), s.id, PresenceStream{Mode: StreamModeService, Subject: s.userID, Label: StreamLabelLoginService}, s.userID, PresenceMeta{})
}

func callPartyInvite(t *testing.T, e *tabletEnv, caller uuid.UUID, payload string) (string, error) {
	t.Helper()
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, caller.String())
	return PartyInviteRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), nil, e.ep.nk, payload)
}

func rpcCode(t *testing.T, err error) (int, string) {
	t.Helper()
	var rerr *runtime.Error
	require.ErrorAs(t, err, &rerr)
	return rerr.Code, rerr.Message
}

// party/invite sends the target's game client the same SNSPartyInviteNotify the tablet's invite does,
// from the caller's in-game party, and stores the invite so the target can accept it in game.
func TestPartyInviteRPCSendsTheInGameInvite(t *testing.T) {
	e := newInviteEnv(t)
	inviter, friend := e.session("inviter", false), e.session("friend", false)
	params, _ := LoadParams(inviter.Context())
	params.xpID = evr.EvrId{PlatformCode: evr.DSC, AccountId: 4242}
	ph := e.tabletParty(70, inviter)
	e.loggedIn(inviter)
	e.loggedIn(friend)

	out, err := callPartyInvite(t, e, inviter.userID, `{"user_id":"`+friend.userID.String()+`"}`)
	require.NoError(t, err)
	require.JSONEq(t, `{"ok":true}`, out)

	require.Equal(t, []evr.Message{&evr.SNSPartyInviteNotify{PartyID: 70, InviterID: 4242}}, sentTo(t, friend))
	require.Empty(t, sentTo(t, inviter))
	list, ok := e.ep.snsPartyInvites.Load(friend.userID)
	require.True(t, ok)
	inv := list.FindByParty(ph.ID)
	require.NotNil(t, inv, "the invite is stored for the in-game accept")
	require.EqualValues(t, 70, inv.SNSPartyID)
	require.Equal(t, inviter.userID, inv.InviterUID)
}

func TestPartyInviteRPCRefusals(t *testing.T) {
	e := newInviteEnv(t)
	inviter, friend, offline, noParty := e.session("inviter", false), e.session("friend", false), e.session("offline", false), e.session("noparty", false)
	e.tabletParty(71, inviter)
	e.loggedIn(inviter)
	e.loggedIn(friend)
	e.loggedIn(noParty)

	for name, c := range map[string]struct {
		caller  uuid.UUID
		payload string
		code    int
		msg     string
	}{
		"no body":        {inviter.userID, `{}`, StatusInvalidArgument, ""},
		"bad json":       {inviter.userID, `nope`, StatusInvalidArgument, ""},
		"bad id":         {inviter.userID, `{"user_id":"x"}`, StatusInvalidArgument, ""},
		"self":           {inviter.userID, `{"user_id":"` + inviter.userID.String() + `"}`, StatusInvalidArgument, ""},
		"caller offline": {offline.userID, `{"user_id":"` + friend.userID.String() + `"}`, StatusFailedPrecondition, "not_in_game"},
		"no party":       {noParty.userID, `{"user_id":"` + friend.userID.String() + `"}`, StatusFailedPrecondition, "not_in_party"},
		"target offline": {inviter.userID, `{"user_id":"` + offline.userID.String() + `"}`, StatusFailedPrecondition, "target_offline"},
	} {
		_, err := callPartyInvite(t, e, c.caller, c.payload)
		code, msg := rpcCode(t, err)
		require.Equal(t, c.code, code, name)
		if c.msg != "" {
			require.Equal(t, c.msg, msg, name)
		}
	}
	require.Empty(t, sentTo(t, friend), "a refused invite sends nothing")

	_, err := PartyInviteRPC(context.Background(), NewRuntimeGoLogger(loggerForTest(t)), nil, e.ep.nk, `{}`)
	code, _ := rpcCode(t, err)
	require.Equal(t, StatusUnauthenticated, code)
}
