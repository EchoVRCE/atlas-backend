package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

func TestPartyRolePlan_TenFillBothTeamsThenTheStands(t *testing.T) {
	roles, overflow, ok := partyRolePlan(evr.TeamBlue, partyRoleOpen{Blue: 4, Orange: 4, Spectator: 8}, 9)
	if !ok {
		t.Fatal("a party of 10 must fit an empty 4v4 match")
	}
	want := []int{evr.TeamBlue, evr.TeamBlue, evr.TeamBlue,
		evr.TeamOrange, evr.TeamOrange, evr.TeamOrange, evr.TeamOrange,
		evr.TeamSpectator, evr.TeamSpectator}
	for i := range want {
		if roles[i] != want[i] {
			t.Fatalf("member %d: role %d, want %d (roles %v)", i, roles[i], want[i], roles)
		}
		if overflow[i] != (want[i] == evr.TeamSpectator) {
			t.Fatalf("member %d: overflow %v", i, overflow[i])
		}
	}
}

func TestPartyRolePlan_LeaderOnOrangeFillsOrangeFirst(t *testing.T) {
	roles, _, ok := partyRolePlan(evr.TeamOrange, partyRoleOpen{Blue: 4, Orange: 4, Spectator: 8}, 4)
	if !ok {
		t.Fatal("expected a plan")
	}
	if roles[0] != evr.TeamOrange || roles[2] != evr.TeamOrange || roles[3] != evr.TeamBlue {
		t.Fatalf("roles %v: want orange x3 then blue", roles)
	}
}

func TestPartyRolePlan_Refusals(t *testing.T) {
	if _, _, ok := partyRolePlan(evr.TeamBlue, partyRoleOpen{Blue: 0, Orange: 4, Spectator: 8}, 1); ok {
		t.Error("no seat for the leader must refuse")
	}
	if _, _, ok := partyRolePlan(evr.TeamBlue, partyRoleOpen{Blue: 1, Orange: 1, Spectator: 1}, 3); ok {
		t.Error("members beyond every role must refuse")
	}
	if _, _, ok := partyRolePlan(evr.TeamSpectator, partyRoleOpen{Blue: 4, Orange: 4, Spectator: 8}, 1); ok {
		t.Error("a spectator leader is not planned")
	}
	if roles, _, ok := partyRolePlan(evr.TeamBlue, partyRoleOpen{Blue: 1}, 0); !ok || len(roles) != 0 {
		t.Error("a leader alone needs only their seat")
	}
}

func TestPartySkipsMatchmaker(t *testing.T) {
	cases := []struct {
		mode evr.Symbol
		size int
		want bool
	}{
		{evr.ModeArenaPublic, 4, false},
		{evr.ModeArenaPublic, 5, true},
		{evr.ModeArenaPublic, 10, true},
		{evr.ModeCombatPublic, 4, false},
		{evr.ModeCombatPublic, 5, true}, // fits a combat team, but not a team the matchmaker forms
		{evr.ModeCombatPublic, 10, true},
		{evr.ModeSocialPublic, 10, false},
	}
	for _, c := range cases {
		if got := partySkipsMatchmaker(c.mode, c.size); got != c.want {
			t.Errorf("partySkipsMatchmaker(%s, %d) = %v, want %v", c.mode, c.size, got, c.want)
		}
	}
}

func TestParsePartyNameIDs(t *testing.T) {
	ids, err := parsePartyNameIDs(`{"ids":["123","123","abc","0","456"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "123" || ids[1] != "456" {
		t.Fatalf("ids %v", ids)
	}
	if _, err := parsePartyNameIDs(`{}`); err == nil {
		t.Error("missing ids must be refused")
	}
	many := make([]string, partyNamesMaxIDs+1)
	for i := range many {
		many[i] = fmt.Sprint(i + 1)
	}
	b, _ := json.Marshal(map[string]any{"ids": many})
	if _, err := parsePartyNameIDs(string(b)); err == nil {
		t.Error("too many ids must be refused")
	}
	if partyDisplayName("", "user") != "user" || partyDisplayName("Disp", "user") != "Disp" {
		t.Error("display name falls back to the username")
	}
}

// partyTestPlayer is reconnectTestPlayer with an EVR-ID of its own (that one derives it from the
// seed's length, so seeds of equal length collide).
func partyTestPlayer(seed string, n int, role int) *EvrMatchPresence {
	p := reconnectTestPlayer(seed, role)
	p.EvrID = evr.EvrId{PlatformCode: 4, AccountId: uint64(5000 + n)}
	p.RoleAlignment = role
	return p
}

// A party of 10 joining an empty public arena match: the leader and 3 on blue, 4 on orange, 2 in
// the stands, and the overflow members are seated as spectators when they arrive.
func TestMatchJoinAttempt_PartyOfTenSeatsEightAndTwoSpectators(t *testing.T) {
	state := reconnectTestState(evr.ModeArenaPublic)
	state.rebuildCache()
	leader := partyTestPlayer("party10-leader", 0, evr.TeamBlue)
	leader.RoleAlignment = evr.TeamBlue
	members := make([]*EvrMatchPresence, 9)
	for i := range members {
		members[i] = partyTestPlayer(fmt.Sprintf("party10-member-%d", i), i+1, evr.TeamUnassigned)
		members[i].RoleAlignment = evr.TeamUnassigned
	}

	m := &EvrMatch{}
	nk := &reconnectTestNakamaModule{}
	next, allowed, reason := m.MatchJoinAttempt(context.Background(), reconnectTestLogger(), nil, nk, nil, 1,
		state, leader, EntrantMetadata{Presence: leader, Reservations: members}.ToMatchMetadata())
	if !allowed {
		t.Fatalf("the leader of a party of 10 was refused: %s", reason)
	}
	state = next.(*MatchLabel)
	if got := state.CommittedRoleCount(evr.TeamBlue); got != 4 {
		t.Errorf("blue committed %d, want 4", got)
	}
	if got := state.CommittedRoleCount(evr.TeamOrange); got != 4 {
		t.Errorf("orange committed %d, want 4", got)
	}
	if got := state.CommittedRoleCount(evr.TeamSpectator); got != 2 {
		t.Errorf("spectators committed %d, want 2", got)
	}

	// Each member arrives with no role of their own, as a follower does.
	counts := map[int]int{}
	for i, member := range members {
		arriving := partyTestPlayer(fmt.Sprintf("party10-member-%d", i), i+1, evr.TeamUnassigned)
		arriving.RoleAlignment = evr.TeamUnassigned
		next, allowed, reason := m.MatchJoinAttempt(context.Background(), reconnectTestLogger(), nil, nk, nil, int64(i+2),
			state, arriving, NewJoinMetadata(arriving).ToMatchMetadata())
		if !allowed {
			t.Fatalf("member %d (%s) was refused: %s", i, member.GetSessionId(), reason)
		}
		state = next.(*MatchLabel)
		seated := &EvrMatchPresence{}
		if err := json.Unmarshal([]byte(reason), seated); err != nil {
			t.Fatalf("member %d: %v", i, err)
		}
		counts[seated.RoleAlignment]++
	}
	if counts[evr.TeamBlue] != 3 || counts[evr.TeamOrange] != 4 || counts[evr.TeamSpectator] != 2 {
		t.Fatalf("members seated %v: want blue 3, orange 4, spectator 2", counts)
	}
}

// A party that does not fit (both teams empty, one spectator seat left) is refused as lobby_full.
func TestMatchJoinAttempt_PartyTooBigForTheMatchIsRefused(t *testing.T) {
	state := reconnectTestState(evr.ModeArenaPublic)
	for i := 0; i < 7; i++ {
		p := partyTestPlayer(fmt.Sprintf("party-full-seated-%d", i), 100+i, evr.TeamSpectator)
		p.RoleAlignment = evr.TeamSpectator
		state.presenceMap[p.GetSessionId()] = p
		state.presenceByEvrID[p.EvrID] = p
	}
	state.rebuildCache()
	leader := partyTestPlayer("party-full-leader", 200, evr.TeamBlue)
	leader.RoleAlignment = evr.TeamBlue
	members := make([]*EvrMatchPresence, 9)
	for i := range members {
		members[i] = partyTestPlayer(fmt.Sprintf("party-full-member-%d", i), 300+i, evr.TeamUnassigned)
	}
	m := &EvrMatch{}
	_, allowed, reason := m.MatchJoinAttempt(context.Background(), reconnectTestLogger(), nil,
		&reconnectTestNakamaModule{}, nil, 1, state, leader,
		EntrantMetadata{Presence: leader, Reservations: members}.ToMatchMetadata())
	if allowed {
		t.Fatal("a party of 10 with one spectator seat left must be refused")
	}
	if reason != ErrJoinRejectReasonLobbyFull.Error() {
		t.Fatalf("reason %q", reason)
	}
}
