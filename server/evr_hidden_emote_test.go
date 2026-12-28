package server

import (
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// The emote that is hidden from other players is hidden in either of the two emote slots, and nothing else is.
func TestHiddenEmote_TheHiddenEmoteIsHiddenInBothSlots(t *testing.T) {
	const hidden, instead, other = "emote_kissy_lips_a", "emote_blink_smiley_a", "emote_dizzy_eyes_a"
	for _, tc := range []struct{ name, first, second, wantFirst, wantSecond string }{
		{"in the first slot", hidden, other, instead, instead}, // the first slot has always set both
		{"in the second slot", other, hidden, other, instead},
		{"in both", hidden, hidden, instead, instead},
		{"in neither", other, instead, other, instead},
	} {
		profile := &EVRProfile{account: &api.Account{User: &api.User{}, Wallet: `{"cosmetic:arena:` + hidden + `":1,"cosmetic:arena:` + other + `":1}`}}
		profile.LoadoutCosmetics.Loadout = evr.DefaultCosmeticLoadout()
		profile.LoadoutCosmetics.Loadout.Emote, profile.LoadoutCosmetics.Loadout.SecondEmote = tc.first, tc.second
		got, owned, err := equippedCosmeticsForProfile(profile, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !owned["arena"][hidden] || !owned["arena"][other] {
			t.Fatal("precondition: the player does not own the two emotes, so they are taken off for that")
		}
		if got.Emote != tc.wantFirst || got.SecondEmote != tc.wantSecond {
			t.Errorf("%s: others see %s and %s, want %s and %s", tc.name, got.Emote, got.SecondEmote, tc.wantFirst, tc.wantSecond)
		}
	}
}
