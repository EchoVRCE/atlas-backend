package server

import (
	"context"
	"slices"
	"testing"
)

// The website's code page, through the table's own permission.

// call is callAs with link/usernamedevice as it is registered.
func (e *linkCodeEnv) call(callerID, ip, userID, code string) (string, int) {
	e.t.Helper()
	for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
		if r.ID != "link/usernamedevice" {
			continue
		}
		perm := DefaultRPCPermission()
		if r.Permission != nil {
			perm = *r.Permission
		}
		return e.callAs(WithRPCAuthorization(r.ID, perm, r.Handler), callerID, ip, userID, code)
	}
	e.t.Fatal("link/usernamedevice is not registered")
	return "", 0
}

// Any signed-in player links his own headset with the code it shows, and the code is used up.
func TestLinkUsernameDevice_APlayerLinksHisOwnHeadset(t *testing.T) {
	e := newLinkCodeEnv(t)
	player := portalTestUser(t, e.db)
	ticket := e.ticket("203.0.113.7")

	if out, code := e.call(player, e.address(), player, ticket.Code); code != 0 || out != `{"success": true}` {
		t.Fatalf("a player with the right code: %q, code %d", out, code)
	}
	if got := unlinkTestDevices(t, e.db, player); !slices.Equal(got, []string{ticket.XPID.Token()}) {
		t.Errorf("the player's headsets = %v, want the one linked", got)
	}
	if _, code := e.call(player, e.address(), player, ticket.Code); code != StatusNotFound {
		t.Errorf("the same code again: code %d, want not found", code)
	}
}

// Global operators could always call it, and still can, for their own account.
func TestLinkUsernameDevice_AnOperatorStillLinks(t *testing.T) {
	e := newLinkCodeEnv(t)
	operator := portalTestUser(t, e.db)
	e.rights(t, operator, GroupGlobalOperators)
	ticket := e.ticket("203.0.113.7")

	if out, code := e.call(operator, e.address(), operator, ticket.Code); code != 0 {
		t.Fatalf("an operator with the right code: %q, code %d", out, code)
	}
	if got := unlinkTestDevices(t, e.db, operator); !slices.Equal(got, []string{ticket.XPID.Token()}) {
		t.Errorf("the operator's headsets = %v, want the one linked", got)
	}
}

// Without a session nothing is linked, whoever is named.
func TestLinkUsernameDevice_WithoutASessionNothingIsLinked(t *testing.T) {
	e := newLinkCodeEnv(t)
	player := portalTestUser(t, e.db)
	ticket := e.ticket("203.0.113.7")

	if _, code := e.call("", e.address(), player, ticket.Code); code != StatusUnauthenticated {
		t.Errorf("a call without a session: code %d, want unauthenticated", code)
	}
	if !e.isGood(ticket.Code) || len(unlinkTestDevices(t, e.db, player)) != 0 {
		t.Error("the call used the code up or linked the headset")
	}
}

// A headset goes to the caller's own account and to no other, an operator's call included.
func TestLinkUsernameDevice_AnotherAccountIsRefused(t *testing.T) {
	e := newLinkCodeEnv(t)
	player, stranger, operator := portalTestUser(t, e.db), portalTestUser(t, e.db), portalTestUser(t, e.db)
	e.rights(t, operator, GroupGlobalOperators)
	ticket := e.ticket("203.0.113.7")

	for name, caller := range map[string]string{"a player": stranger, "an operator": operator} {
		if _, code := e.call(caller, e.address(), player, ticket.Code); code != StatusPermissionDenied {
			t.Errorf("%s for another account: code %d, want permission denied", name, code)
		}
	}
	if !e.isGood(ticket.Code) || len(unlinkTestDevices(t, e.db, player)) != 0 {
		t.Error("the call used the code up or linked the headset")
	}
}

// A headset that is another account's already stays there.
func TestLinkUsernameDevice_AHeadsetOfAnotherAccountStaysThere(t *testing.T) {
	e := newLinkCodeEnv(t)
	owner, stranger := portalTestUser(t, e.db), portalTestUser(t, e.db)
	ticket := e.ticket("203.0.113.7")
	if err := e.nk.LinkDevice(context.Background(), owner, ticket.XPID.Token()); err != nil {
		t.Fatal(err)
	}

	if out, code := e.call(stranger, e.address(), stranger, ticket.Code); code == 0 {
		t.Errorf("the headset of another account was linked: %q", out)
	}
	if got := unlinkTestDevices(t, e.db, stranger); len(got) != 0 {
		t.Errorf("the stranger's headsets = %v, want none", got)
	}
	if got := unlinkTestDevices(t, e.db, owner); !slices.Equal(got, []string{ticket.XPID.Token()}) {
		t.Errorf("the owner's headsets = %v, want his own", got)
	}
}
