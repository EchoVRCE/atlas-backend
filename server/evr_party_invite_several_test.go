package server

import (
	"context"
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// With several invites open, accepting one puts the player into the party of the inviter they answered.

// sendTabletInvite sends an invite as the tablet does, from the inviter's party, to a player whose game is on.
func (e *partyHandlerEnv) sendTabletInvite(from, to *sessionWS) {
	e.t.Helper()
	e.tracker.Track(context.Background(), to.id, PresenceStream{Mode: StreamModeService, Subject: to.userID, Label: StreamLabelLoginService}, to.userID, PresenceMeta{})
	require.NoError(e.t, e.ep.snsPartySendInviteRequest(from.Context(), loggerForTest(e.t), from,
		&evr.SNSPartySendInviteRequest{TargetUserID: e.accounts[to]}))
}

// answerTabletInvite answers the invite of the inviter the game names: param 1 accepts, 0 declines.
func (e *partyHandlerEnv) answerTabletInvite(invitee, inviter *sessionWS, param uint32) {
	e.t.Helper()
	params, _ := LoadParams(inviter.Context())
	require.NoError(e.t, e.ep.snsPartyRespondToInviteRequest(invitee.Context(), loggerForTest(e.t), invitee,
		&evr.SNSPartyRespondToInviteRequest{Param: param, TargetUserUUID: params.xpID.UUID()}))
}

// threeInvitesWorld is two members of one party and a player of another, who have all invited the same player, in
// that order.
func threeInvitesWorld(t *testing.T) (e *partyHandlerEnv, first, second, other, invitee *sessionWS, theirs, another *PartyHandler) {
	t.Helper()
	e = newPartyHandlerEnv(t)
	first, second, other, invitee = e.session("first", true), e.session("second", true), e.session("other", true), e.session("invitee", true)
	theirs, another = e.party(2401, first, second), e.party(2402, other)
	for _, inviter := range []*sessionWS{first, second, other} {
		e.sendTabletInvite(inviter, invitee)
	}
	require.Len(t, sentTo(t, invitee), 3, "the player's game is sent three invites")
	return e, first, second, other, invitee, theirs, another
}

func TestPartyInvite_AcceptJoinsTheNamedInvitersParty(t *testing.T) {
	e, first, _, other, invitee, theirs, another := threeInvitesWorld(t)

	e.answerTabletInvite(invitee, first, 1)

	require.False(t, e.inParty(invitee, another), "the accepted invite was not from this party")
	require.True(t, e.inParty(invitee, theirs), "the accepted invite was from this party")
	id, snsID := e.currentParty(invitee)
	require.Equal(t, theirs.ID, id)
	require.EqualValues(t, 2401, snsID)
	require.Empty(t, sentTo(t, other), "the other party hears nothing of it")
	list, ok := e.ep.snsPartyInvites.Load(invitee.userID)
	require.True(t, ok)
	require.NotNil(t, list.FindByParty(another.ID), "the other party's invite stays pending")
	require.Nil(t, list.FindByParty(theirs.ID), "the joined party's invites are used up")
}

// The join used up both members' invites. The second member's may still be shown: accepting it must not
// take the player out of the party they are in and into the one invite that is left.
func TestPartyInvite_AUsedUpInviteTakesNobodyElses(t *testing.T) {
	e, first, second, _, invitee, theirs, another := threeInvitesWorld(t)
	e.answerTabletInvite(invitee, first, 1)
	sentTo(t, invitee)

	e.answerTabletInvite(invitee, second, 1)

	require.True(t, e.inParty(invitee, theirs), "the player stays in the party they joined")
	require.False(t, e.inParty(invitee, another))
	require.Equal(t, []evr.Message{&evr.SNSPartyJoinFailure{PartyID: 0, ErrorCode: 1}}, sentTo(t, invitee),
		"an accept that matches no pending invite is answered")
}

// Declining one member's invite leaves the others' alone: the other party's, and the same party's from
// another member, which can still be accepted.
func TestPartyInvite_DecliningOneInviteKeepsTheOthers(t *testing.T) {
	e, first, second, _, invitee, theirs, another := threeInvitesWorld(t)

	e.answerTabletInvite(invitee, first, 0)

	require.Empty(t, sentTo(t, invitee))
	list, ok := e.ep.snsPartyInvites.Load(invitee.userID)
	require.True(t, ok)
	require.NotNil(t, list.FindByParty(another.ID), "the other party's invite stays pending")

	e.answerTabletInvite(invitee, second, 1)
	require.True(t, e.inParty(invitee, theirs), "the second member's invite was not declined")
	require.False(t, e.inParty(invitee, another))
}
