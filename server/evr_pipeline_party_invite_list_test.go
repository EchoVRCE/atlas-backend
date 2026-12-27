package server

import (
	"testing"

	"github.com/gofrs/uuid/v5"
)

// An inviter's new invite replaces their old one, whose party may be gone, so accepting takes the live party.
func TestSNSPartyInviteListNewestPerInviter(t *testing.T) {
	inviter, other := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	oldParty, newParty, otherParty := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
	var l snsPartyInviteList
	l.Add(&snsPartyInvite{PartyUUID: oldParty, SNSPartyID: 1, InviterUID: inviter})
	l.Add(&snsPartyInvite{PartyUUID: otherParty, SNSPartyID: 2, InviterUID: other})
	l.Add(&snsPartyInvite{PartyUUID: newParty, SNSPartyID: 3, InviterUID: inviter})
	if l.Count() != 2 {
		t.Fatalf("count = %d, want 2", l.Count())
	}
	if l.FindByParty(oldParty) != nil {
		t.Fatal("the inviter's old invite is still listed")
	}
	if l.FindByParty(newParty) == nil || l.FindByParty(otherParty) == nil {
		t.Fatal("a live invite was dropped")
	}
}
