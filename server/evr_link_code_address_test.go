package server

import (
	"context"
	"testing"
)

// The game that showed the code logs in from an address the player approved with it, as after the bot's /link.
func TestLinkUsernameDevice_ApprovesTheGamesAddress(t *testing.T) {
	e := newLinkCodeEnv(t)
	player := portalTestUser(t, e.db)
	const gameIP, browserIP = "203.0.113.7", "203.0.113.8"
	ticket := e.ticket(gameIP)

	if code := e.link(player, browserIP, ticket.Code); code != 0 {
		t.Fatalf("the link: code %d", code)
	}
	history := NewLoginHistory(player)
	if err := StorableRead(context.Background(), e.nk, player, history, false); err != nil {
		t.Fatal(err)
	}
	if !history.IsAuthorizedIP(gameIP) {
		t.Error("the game's address is not approved: its first login would be asked to confirm it")
	}
	if history.IsAuthorizedIP(browserIP) {
		t.Error("the browser's address is approved; only the game's was to be")
	}
}

// A code that is not four characters is refused, and nothing is used up.
func TestLinkUsernameDevice_ACodeOfAnotherLengthIsRefused(t *testing.T) {
	e := newLinkCodeEnv(t)
	player := portalTestUser(t, e.db)
	ticket := e.ticket("203.0.113.7")
	for _, code := range []string{ticket.Code[:3], ticket.Code + "A", " " + ticket.Code} {
		if got := e.link(player, e.address(), code); got != StatusInvalidArgument {
			t.Errorf("%d characters: code %d, want invalid argument", len(code), got)
		}
	}
	if !e.isGood(ticket.Code) || len(unlinkTestDevices(t, e.db, player)) != 0 {
		t.Error("a refused call used the code up or linked the headset")
	}
}
