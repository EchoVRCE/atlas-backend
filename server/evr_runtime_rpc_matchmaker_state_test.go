package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"go.uber.org/atomic"
)

// matchmakerStateFixture is a matchmaker with three tickets: solo's (who blocked blocked), other's, and a party's,
// filed by its leader for the leader and the member.
type matchmakerStateFixture struct {
	mm                                    *LocalMatchmaker
	solo, other, leader, member, blocked  uuid.UUID
	soloTicket, otherTicket, partyTicket  string
	soloSession, partyID, leaderPartyNode string
}

func newMatchmakerStateFixture(t *testing.T) *matchmakerStateFixture {
	t.Helper()
	mm, cleanup := createLightMatchmaker(t, loggerForTest(t))
	t.Cleanup(cleanup)
	mm.statsSnapshot = atomic.NewPointer(&api.MatchmakerStats{TicketCount: 3})

	before := globalMatchmaker.Swap(mm)
	t.Cleanup(func() { globalMatchmaker.Store(before) })

	id := func() uuid.UUID { return uuid.Must(uuid.NewV4()) }
	f := &matchmakerStateFixture{mm: mm, solo: id(), other: id(), leader: id(), member: id(), blocked: id()}
	f.partyID = id().String() + "." + partyTestNode

	add := func(partyID string, users ...uuid.UUID) (ticket, sessionID string) {
		presences := make([]*MatchmakerPresence, 0, len(users))
		for _, u := range users {
			sid := id()
			presences = append(presences, &MatchmakerPresence{UserId: u.String(), SessionId: sid.String(),
				Username: "name-" + u.String(), Node: mm.node, SessionID: sid})
		}
		if partyID == "" {
			sessionID = presences[0].SessionId
		}
		// The properties and the query as LobbySessionParameters.MatchmakingParameters and addTicket make them.
		query := "+properties.game_mode:echo_arena -properties.blocked_ids:/.*" + users[0].String() + ".*/"
		stringProps := map[string]string{
			"game_mode": "echo_arena", "group_id": "group", "version_lock": "lock", "display_name": "filed-the-ticket",
			"submission_time": "2026-01-01T00:00:00Z", "priority_threshold": "2026-01-01T00:04:00Z",
			"blocked_ids": f.blocked.String() + " " + f.other.String(), "has_suspension_history": "true", "query": query,
		}
		numericProps := map[string]float64{"rating_mu": 25, RTTPropertyPrefix + EncodeEndpointID("192.0.2.1"): 40}
		ticket, _, err := mm.Add(context.Background(), presences, sessionID, partyID, query, 2, 8, 2, stringProps, numericProps)
		if err != nil {
			t.Fatalf("add ticket: %v", err)
		}
		return ticket, sessionID
	}
	f.soloTicket, f.soloSession = add("", f.solo)
	f.otherTicket, _ = add("", f.other)
	f.partyTicket, _ = add(f.partyID, f.leader, f.member)
	return f
}

func (f *matchmakerStateFixture) call(t *testing.T, caller uuid.UUID, operator bool) (string, MatchmakerStateResponse) {
	t.Helper()
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, caller.String())
	ctx = WithUserPermissions(ctx, &UserPermissions{IsGlobalOperator: operator})
	out, err := MatchmakerStateRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), nil, nil, "{}")
	if err != nil {
		t.Fatalf("matchmaker/state: %v", err)
	}
	var resp MatchmakerStateResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("answer is not the page's shape: %v", err)
	}
	return out, resp
}

func TestMatchmakerStateRPC_StrangerSeesNoTicket(t *testing.T) {
	f := newMatchmakerStateFixture(t)
	out, resp := f.call(t, uuid.Must(uuid.NewV4()), false)

	if resp.Index == nil || len(resp.Index) != 0 {
		t.Errorf("index = %v, want an empty list", resp.Index)
	}
	if resp.Stats.GetTicketCount() != 3 {
		t.Errorf("stats ticket count = %d, want 3", resp.Stats.GetTicketCount())
	}
	for _, secret := range []string{f.solo.String(), f.other.String(), f.leader.String(), f.member.String(), f.blocked.String(),
		f.soloSession, f.partyID, f.soloTicket, f.otherTicket, f.partyTicket} {
		if strings.Contains(out, secret) {
			t.Errorf("a stranger's answer carries %s", secret)
		}
	}
}

func TestMatchmakerStateRPC_PlayerSeesOnlyTheirOwnTicket(t *testing.T) {
	f := newMatchmakerStateFixture(t)

	for _, tc := range []struct {
		name   string
		caller uuid.UUID
		ticket string
		party  []uuid.UUID // everybody on the ticket
	}{
		{"alone", f.solo, f.soloTicket, []uuid.UUID{f.solo}},
		{"party leader", f.leader, f.partyTicket, []uuid.UUID{f.leader, f.member}},
		{"party member", f.member, f.partyTicket, []uuid.UUID{f.leader, f.member}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, resp := f.call(t, tc.caller, false)
			if len(resp.Index) != 1 {
				t.Fatalf("got %d tickets, want 1", len(resp.Index))
			}
			got := resp.Index[0]
			if got.Ticket != tc.ticket || got.Count != len(tc.party) {
				t.Errorf("ticket %s with count %d, want %s with %d", got.Ticket, got.Count, tc.ticket, len(tc.party))
			}
			// The caller's own party, by ID and name; the caller's own presence is whole.
			if len(got.Presences) != len(tc.party) {
				t.Fatalf("%d presences, want the %d of the party", len(got.Presences), len(tc.party))
			}
			for i, p := range got.Presences {
				self := p.UserId == tc.caller.String()
				if p.UserId != tc.party[i].String() || p.Username != "name-"+p.UserId || (p.SessionId != "") != self || (p.Node != "") != self {
					t.Errorf("presence %d = %+v, want %s", i, *p, tc.party[i])
				}
			}
			// What the portal's pages read of a ticket is still there.
			for _, k := range []string{"display_name", "game_mode", "group_id", "submission_time", "priority_threshold", "version_lock"} {
				if got.StringProperties[k] == "" {
					t.Errorf("string property %s is gone", k)
				}
			}
			// Of the numbers the rating, and no latency: its key is a game server host's encoded address.
			if len(got.NumericProperties) != 1 || got.NumericProperties["rating_mu"] != 25 || strings.Contains(out, RTTPropertyPrefix) {
				t.Errorf("numeric properties = %v, want the rating and no latency", got.NumericProperties)
			}
			if got.Query != "" || len(got.StringProperties) != 6 {
				t.Errorf("query %q, string properties %v: want no query and the six the pages read", got.Query, got.StringProperties)
			}
			// Nobody else's id in any field, and nobody else's session.
			for _, id := range []uuid.UUID{f.solo, f.other, f.leader, f.member, f.blocked} {
				if !slices.Contains(tc.party, id) && strings.Contains(out, id.String()) {
					t.Errorf("the answer carries the id %s of a player who is not on the ticket", id)
				}
			}
			for _, e := range f.mm.Extract() {
				for _, p := range e.Presences {
					if p.UserId != tc.caller.String() && strings.Contains(out, p.SessionId) {
						t.Errorf("the answer carries the session of %s", p.UserId)
					}
				}
			}
		})
	}

	// The matchmaker's own tickets are untouched.
	for _, e := range f.mm.Extract() {
		if e.Query == "" || e.StringProperties["blocked_ids"] == "" || len(e.NumericProperties) != 2 || len(e.Presences) != e.Count {
			t.Errorf("the call changed the matchmaker's own ticket %s", e.Ticket)
		}
	}
}

func TestMatchmakerStateRPC_OperatorSeesEveryTicketAsBefore(t *testing.T) {
	f := newMatchmakerStateFixture(t)
	_, resp := f.call(t, uuid.Must(uuid.NewV4()), true)

	want := MatchmakerStateResponse{Stats: f.mm.GetStats(), Index: f.mm.Extract()}
	byTicket := func(a, b *MatchmakerExtract) int { return strings.Compare(a.Ticket, b.Ticket) }
	slices.SortFunc(want.Index, byTicket)
	slices.SortFunc(resp.Index, byTicket)
	if len(resp.Index) != 3 {
		t.Fatalf("an operator got %d tickets, want 3", len(resp.Index))
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(resp)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("an operator's answer changed:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestMatchmakerStateRPC_NoSessionRefused(t *testing.T) {
	newMatchmakerStateFixture(t)
	logger := NewRuntimeGoLogger(loggerForTest(t))

	registered := func(ctx context.Context) (string, error) {
		for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
			if r.ID == "matchmaker/state" {
				return WithRPCAuthorization(r.ID, *r.Permission, r.Handler)(ctx, logger, nil, nil, "{}")
			}
		}
		return "", errors.New("matchmaker/state is not registered")
	}
	direct := func(ctx context.Context) (string, error) {
		return MatchmakerStateRPC(ctx, logger, nil, nil, "{}")
	}
	for name, call := range map[string]func(context.Context) (string, error){"registered": registered, "handler": direct} {
		out, err := call(context.Background())
		var rerr *runtime.Error
		if !errors.As(err, &rerr) || rerr.Code != StatusUnauthenticated || out != "" {
			t.Errorf("%s: a call with no session got (%q, %v), want the unauthenticated error", name, out, err)
		}
	}
}
