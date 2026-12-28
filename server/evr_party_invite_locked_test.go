package server

import (
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// A locked party queues its joins for the leader's approval, which no game client can give. The leader's own
// invite is that approval.

// lockTabletParty locks the party as its leader's game does.
func (e *partyHandlerEnv) lockTabletParty(leader *sessionWS, ph *PartyHandler) {
	e.t.Helper()
	require.NoError(e.t, e.ep.snsPartyLockRequest(leader.Context(), loggerForTest(e.t), leader, &evr.SNSPartyLockRequest{}))
	require.False(e.t, snsPartyIsOpen(ph), "locked")
}

// inviteAndAccept sends an invite from the inviter's party and has the invitee accept it.
func (e *partyHandlerEnv) inviteAndAccept(inviter, invitee *sessionWS) {
	e.t.Helper()
	e.sendTabletInvite(inviter, invitee)
	require.Equal(e.t, []string{"*evr.SNSPartyInviteNotify"}, typeNames(sentTo(e.t, invitee)))
	e.acceptTabletInvite(inviter, invitee)
}

func (e *partyHandlerEnv) acceptTabletInvite(inviter, invitee *sessionWS) {
	e.t.Helper()
	params, _ := LoadParams(inviter.Context())
	require.NoError(e.t, e.ep.snsPartyRespondToInviteRequest(invitee.Context(), loggerForTest(e.t), invitee,
		&evr.SNSPartyRespondToInviteRequest{Param: 1, TargetUserUUID: params.xpID.UUID()}))
}

func queuedJoinRequests(ph *PartyHandler) int {
	ph.RLock()
	defer ph.RUnlock()
	return len(ph.joinRequests)
}

func TestLockedParty_TheLeadersInviteAdmitsIntoALockedParty(t *testing.T) {
	e := newPartyHandlerEnv(t)
	leader, member, invitee, oldMate := e.session("leader", true), e.session("member", true), e.session("invitee", true), e.session("oldmate", true)
	ph := e.party(2501, leader, member)
	old := e.party(2502, oldMate, invitee)
	e.lockTabletParty(leader, ph)
	sentTo(t, leader)
	sentTo(t, member)

	e.inviteAndAccept(leader, invitee)

	got := sentTo(t, invitee)
	require.Contains(t, typeNames(got), typeJoinSuccess, "the player is told they are in")
	require.Equal(t, &evr.SNSPartyJoinSuccess{PartyID: 2501, OwnerID: e.accounts[leader]}, got[len(got)-1])
	require.Contains(t, typeNames(sentTo(t, leader)), typeJoinNotify, "the leader is told")
	require.Contains(t, typeNames(sentTo(t, member)), typeJoinNotify, "the other member is told")
	require.True(t, e.inParty(invitee, ph))
	require.False(t, e.inParty(invitee, old), "the old party is left")
	require.Equal(t, 3, ph.members.Size())
	require.Zero(t, queuedJoinRequests(ph), "no request stays open")
	require.False(t, snsPartyIsOpen(ph), "the party stays locked for everybody else")
}

// A player who had asked to join the locked party and was then invited by its leader gets in, and their
// waiting request goes with it.
func TestLockedParty_TheLeadersInviteEndsAWaitingRequest(t *testing.T) {
	e := newPartyHandlerEnv(t)
	leader, invitee := e.session("leader", true), e.session("invitee", true)
	ph := e.party(2503, leader)
	e.lockTabletParty(leader, ph)
	require.NoError(t, e.ep.snsPartyJoinRequest(invitee.Context(), loggerForTest(t), invitee, &evr.SNSPartyJoinRequest{PartyID: 2503}))
	require.Empty(t, sentTo(t, invitee), "a join of a locked party waits for the leader")
	require.Equal(t, 1, queuedJoinRequests(ph))

	e.inviteAndAccept(leader, invitee)

	require.Contains(t, typeNames(sentTo(t, invitee)), typeJoinSuccess)
	require.True(t, e.inParty(invitee, ph))
	require.Zero(t, queuedJoinRequests(ph))
}

// The lock still holds for everybody the leader did not invite: a member's invite, and an invite of a
// player who led the party when they sent it and does not any more, wait for the leader as before.
func TestLockedParty_OnlyTheLeadersInviteAdmits(t *testing.T) {
	e := newPartyHandlerEnv(t)
	leader, member, invitee, late := e.session("leader", true), e.session("member", true), e.session("invitee", true), e.session("late", true)
	ph := e.party(2504, leader, member)
	e.lockTabletParty(leader, ph)

	e.inviteAndAccept(member, invitee)
	require.Empty(t, sentTo(t, invitee))
	require.False(t, e.inParty(invitee, ph))
	require.Equal(t, 1, queuedJoinRequests(ph))

	e.sendTabletInvite(leader, late)
	sentTo(t, late)
	memberParams, _ := LoadParams(member.Context())
	require.NoError(t, e.ep.snsPartyPassOwnershipRequest(leader.Context(), loggerForTest(t), leader,
		&evr.SNSPartyPassOwnershipRequest{TargetUserUUID: memberParams.xpID.UUID()}))
	e.acceptTabletInvite(leader, late)
	require.Empty(t, sentTo(t, late))
	require.False(t, e.inParty(late, ph))
	require.Equal(t, 2, queuedJoinRequests(ph))
}

// An invite ends with a kick: a player who came in by asking, their invite unanswered, and was kicked does
// not get back into the locked party on the old invite.
func TestLockedParty_AKickEndsTheInvite(t *testing.T) {
	e := newPartyHandlerEnv(t)
	leader, guest := e.session("leader", true), e.session("guest", true)
	ph := e.party(2506, leader)
	e.sendTabletInvite(leader, guest)
	require.NoError(t, e.ep.snsPartyJoinRequest(guest.Context(), loggerForTest(t), guest, &evr.SNSPartyJoinRequest{PartyID: 2506}))
	require.True(t, e.inParty(guest, ph))
	require.NoError(t, e.ep.snsPartyKickRequest(leader.Context(), loggerForTest(t), leader, e.kickRequest(guest)))
	require.False(t, e.inParty(guest, ph))
	e.lockTabletParty(leader, ph)
	sentTo(t, guest)

	e.acceptTabletInvite(leader, guest)

	require.False(t, e.inParty(guest, ph), "the kick ended the invite")
	require.Zero(t, queuedJoinRequests(ph))
	require.Equal(t, []evr.Message{&evr.SNSPartyJoinFailure{PartyID: 0, ErrorCode: 1}}, sentTo(t, guest))
}

// A full party refuses the leader's invite with the reason, locked or not.
func TestLockedParty_AFullLockedPartyStillRefuses(t *testing.T) {
	e := newPartyHandlerEnv(t)
	leader, invitee := e.session("leader", true), e.session("invitee", true)
	ph := e.party(2505, leader, e.session("b", true), e.session("c", true), e.session("d", true))
	e.lockTabletParty(leader, ph)

	e.inviteAndAccept(leader, invitee)

	require.Equal(t, []evr.Message{&evr.SNSPartyJoinFailure{PartyID: 2505, ErrorCode: 5}}, sentTo(t, invitee))
	require.False(t, e.inParty(invitee, ph))
}
