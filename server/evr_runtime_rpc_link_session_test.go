package server

import (
	"slices"
	"testing"
)

// A headset is linked by the player's own session alone: neither a refresh token nor an impersonated session links one,
// and the code it was sent stays good.
func TestLinkUsernameDevice_OnlyThePlayersOwnSessionLinks(t *testing.T) {
	e := newLinkCodeEnv(t)
	operator := portalTestUser(t, e.db)

	for name, vars := range map[string]map[string]string{
		"a refresh token":                     {"refresh": "true"},
		"a refresh token with a Discord id":   {"refresh": "true", "did": "1"},
		"an impersonated session":             {"impersonated_by": operator},
		"an impersonated session's refresher": {"impersonated_by": operator, "refresh": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			player := portalTestUser(t, e.db)
			ticket := e.ticket("203.0.113.7")

			e.vars = vars
			if out, code := e.call(player, e.address(), player, ticket.Code); code != StatusPermissionDenied {
				t.Errorf("%q, code %d, want permission denied", out, code)
			}
			if !e.isGood(ticket.Code) || len(unlinkTestDevices(t, e.db, player)) != 0 {
				t.Fatal("the call used the code up or linked the headset")
			}

			// The same player's own session, as the website's sign-in makes it, links with that code.
			e.vars = map[string]string{"did": "1"}
			if out, code := e.call(player, e.address(), player, ticket.Code); code != 0 {
				t.Fatalf("his own session: %q, code %d", out, code)
			}
			if got := unlinkTestDevices(t, e.db, player); !slices.Equal(got, []string{ticket.XPID.Token()}) {
				t.Errorf("the player's headsets = %v, want the one linked", got)
			}
		})
	}
}
