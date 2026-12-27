package server

import (
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestClassifyLockoutTarget(t *testing.T) {
	cases := []struct {
		in   string
		kind lockoutTargetKind
		want string
	}{
		{"11111111-2222-4333-8444-555555555555", lockoutTargetUserID, "11111111-2222-4333-8444-555555555555"},
		{"100000000000000001", lockoutTargetDiscordID, "100000000000000001"},
		{"<@100000000000000001>", lockoutTargetDiscordID, "100000000000000001"},
		{"<@!100000000000000001>", lockoutTargetDiscordID, "100000000000000001"},
		{"DMO-1000000000000000001", lockoutTargetEvrID, "DMO-1000000000000000001"},
		{" dmo-1000000000000000001 ", lockoutTargetEvrID, "DMO-1000000000000000001"},
		{"he_is_the_cat", lockoutTargetUsername, "he_is_the_cat"},
		{"some-name", lockoutTargetUsername, "some-name"},
		{"12345", lockoutTargetUsername, "12345"}, // too short for a Discord ID
	}
	for _, c := range cases {
		kind, got := classifyLockoutTarget(c.in)
		if kind != c.kind || got != c.want {
			t.Errorf("%q: got (%d, %q), want (%d, %q)", c.in, kind, got, c.kind, c.want)
		}
	}
}

func TestLockoutChoiceName(t *testing.T) {
	m := func(nick, global, user string) *discordgo.Member {
		return &discordgo.Member{Nick: nick, User: &discordgo.User{Username: user, GlobalName: global}}
	}
	if got := lockoutChoiceName(m("Cat", "", "he_is_the_cat")); got != "Cat (@he_is_the_cat)" {
		t.Errorf("nick: %q", got)
	}
	if got := lockoutChoiceName(m("", "Kitty", "he_is_the_cat")); got != "Kitty (@he_is_the_cat)" {
		t.Errorf("global name: %q", got)
	}
	if got := lockoutChoiceName(m("", "", "he_is_the_cat")); got != "@he_is_the_cat" {
		t.Errorf("username only: %q", got)
	}
	if got := lockoutChoiceName(m(strings.Repeat("x", 120), "", "u")); len([]rune(got)) != 100 {
		t.Errorf("not cut to 100: %d", len([]rune(got)))
	}
}
