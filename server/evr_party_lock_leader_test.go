package server

import (
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// Only the party's leader may lock and unlock it, as for the join policy; a
// member is refused, the party stays as it is and nobody is told of a change.
func TestPartyLock_OnlyTheLeaderLocksAndUnlocks(t *testing.T) {
	e := newPartyHandlerEnv(t)
	leader, member := e.session("leader", true), e.session("member", true)
	ph := e.party(3001, leader, member)
	lock := func(s *sessionWS) {
		require.NoError(t, e.ep.snsPartyLockRequest(s.Context(), loggerForTest(t), s, &evr.SNSPartyLockRequest{}))
	}
	unlock := func(s *sessionWS) {
		require.NoError(t, e.ep.snsPartyUnlockRequest(s.Context(), loggerForTest(t), s, &evr.SNSPartyUnlockRequest{}))
	}

	lock(member)
	require.True(t, snsPartyIsOpen(ph), "a member's lock must not lock the party")
	require.Equal(t, []evr.Message{&evr.SNSPartyLockFailure{ErrorCode: 2}}, sentTo(t, member))
	require.Empty(t, sentTo(t, leader))

	lock(leader)
	require.False(t, snsPartyIsOpen(ph))
	require.Equal(t, []string{"*evr.SNSPartyLockNotify", "*evr.SNSPartyLockSuccess"}, typeNames(sentTo(t, leader)))
	require.Equal(t, []string{"*evr.SNSPartyLockNotify"}, typeNames(sentTo(t, member)))

	unlock(member)
	require.False(t, snsPartyIsOpen(ph), "a member's unlock must not unlock the party")
	require.Equal(t, []evr.Message{&evr.SNSPartyUnlockFailure{ErrorCode: 2}}, sentTo(t, member))
	require.Empty(t, sentTo(t, leader))

	unlock(leader)
	require.True(t, snsPartyIsOpen(ph))
	require.Equal(t, []string{"*evr.SNSPartyUnlockNotify", "*evr.SNSPartyUnlockSuccess"}, typeNames(sentTo(t, leader)))

	// The right goes with the lead.
	memberParams, _ := LoadParams(member.Context())
	require.NoError(t, e.ep.snsPartyPassOwnershipRequest(leader.Context(), loggerForTest(t), leader,
		&evr.SNSPartyPassOwnershipRequest{TargetUserUUID: memberParams.xpID.UUID()}))
	lock(leader)
	require.True(t, snsPartyIsOpen(ph), "the old leader is a member now")
	lock(member)
	require.False(t, snsPartyIsOpen(ph), "the new leader may lock")
}
