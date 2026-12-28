package server

import "github.com/heroiclabs/nakama/v3/server/evr"

// A party joining a public arena or combat match together (a tablet party of up to SNSPartyMaxSize)
// is seated by partyRolePlan: the leader keeps the role they were given, the members fill the
// leader's team, then the other team, then the stands. A party of 10 entering an empty arena match
// therefore plays 4 against 4 (the leader's 4 on one team, the next 4 on the other) and the last 2
// watch. A combat team has a fifth seat, so there all 10 play; the join gate offers a party of up to
// 8 only four seats a team, so that it still plays 4 against 4 and not 5 against 3. Before this,
// every reservation took the leader's role and the gate counted the whole party against that one
// role, so a party bigger than a team could not join at all.

// partyRoleOpen is the open seats per role a plan draws on.
type partyRoleOpen struct {
	Blue, Orange, Spectator int
}

// partyRolePlan gives the role of each of `members` reservations joining with a leader in
// `leaderRole` (blue or orange). ok is false when the leader's role has no seat or the members do
// not all fit; roles is then nil. overflow[i] is true for a member put in the stands.
func partyRolePlan(leaderRole int, open partyRoleOpen, members int) (roles []int, overflow []bool, ok bool) {
	other := evr.TeamOrange
	switch leaderRole {
	case evr.TeamBlue:
	case evr.TeamOrange:
		other = evr.TeamBlue
	default:
		return nil, nil, false
	}
	seats := map[int]int{evr.TeamBlue: open.Blue, evr.TeamOrange: open.Orange, evr.TeamSpectator: open.Spectator}
	if seats[leaderRole] < 1 {
		return nil, nil, false
	}
	seats[leaderRole]--
	order := []int{leaderRole, other, evr.TeamSpectator}
	roles = make([]int, 0, members)
	overflow = make([]bool, 0, members)
	for i := 0; i < members; i++ {
		placed := false
		for _, r := range order {
			if seats[r] > 0 {
				seats[r]--
				roles = append(roles, r)
				overflow = append(overflow, r == evr.TeamSpectator)
				placed = true
				break
			}
		}
		if !placed {
			return nil, nil, false
		}
	}
	return roles, overflow, true
}

// partySkipsMatchmaker reports whether a party finding a match in `mode` gets a match of its own at
// once instead of a matchmaker ticket: a public arena or combat party bigger than the teams the
// matchmaker forms (it builds teams from tickets, and a ticket never spans both teams).
func partySkipsMatchmaker(mode evr.Symbol, partySize int) bool {
	switch mode {
	case evr.ModeArenaPublic, evr.ModeCombatPublic:
		return partySize > matchmakerTeamSize
	}
	return false
}
