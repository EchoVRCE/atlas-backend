package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// openMatchQueries are searches that everybody may make: they reach the match
// list as they were written.
var openMatchQueries = []string{
	"",
	"*",
	"+label.mode:echo_arena",
	"+label.open:T +label.size:>=2",
	"+label.lobby_type:public -label.mode:social_2.0",
	"+label.group_id:/(7d3c1c1e-0000-4000-8000-000000000001)/",
	"+label.broadcaster.group_ids:/(7d3c1c1e-0000-4000-8000-000000000001)/ +label.broadcaster.region_codes:/(default)/",
	"label.broadcaster.default_region:us-test-1^5 label.broadcaster.country_code:ZZ",
	"+label.broadcaster.city:Testville",
	`+label.start_time:>="2026-01-01T00:00:00Z"`,
	"+label.players.user_id:7d3c1c1e-0000-4000-8000-000000000002",
	"arena",
}

// privateMatchQueries search on a field that tells an address, a place or a
// login's id, in each form that the query language has.
var privateMatchQueries = []string{
	"label_string:x",
	"+label.broadcaster.sid:x",
	"+label.broadcaster.endpoint:x",
	`+label.broadcaster.endpoint:"x"`,
	"+label.broadcaster.endpoint:x*",
	"+label.broadcaster.endpoint:/x/",
	"+label.broadcaster.endpoint:x~1",
	"-label.broadcaster.endpoint:x",
	"label.broadcaster.endpoint:x^2",
	"+label.mode:echo_arena +label.open:T label.broadcaster.endpoint_id:x",
	"+label.broadcaster.geohash:x",
	"+label.broadcaster.latitude:>1",
	"+label.broadcaster.longitude:-1",
	"+label.broadcaster.asn:64500",
	"+label.players.client_ip:x",
	"+label.players.session_id:x",
	"+label.players.geohash:x",
}

// queryRecordingNK keeps the queries that reached the match list.
type queryRecordingNK struct {
	locationLabelNK
	queries []string
}

func (n *queryRecordingNK) MatchList(ctx context.Context, limit int, authoritative bool, label string, minSize, maxSize *int, query string) ([]*api.Match, error) {
	n.queries = append(n.queries, query)
	return n.locationLabelNK.MatchList(ctx, limit, authoritative, label, minSize, maxSize, query)
}

func requirePermissionDenied(t *testing.T, err error, query string) {
	t.Helper()
	var runtimeErr *runtime.Error
	require.True(t, errors.As(err, &runtimeErr), "%s: %v", query, err)
	require.Equal(t, StatusPermissionDenied, runtimeErr.Code, query)
	require.Contains(t, runtimeErr.Message, GroupGlobalPrivateDataAccess, query)
}

func TestMatchRPC_AddressSearchNeedsPrivateDataAccess(t *testing.T) {
	ask := func(query string, member bool) ([]string, error) {
		nk := &queryRecordingNK{locationLabelNK: locationLabelNK{label: newLocationTestLabel(t)}}
		payload, err := json.Marshal(MatchRpcRequest{Query: query})
		require.NoError(t, err)
		_, err = MatchRPC(matchRPCContext(uuid.Must(uuid.NewV4()).String()), nil, openStubMembershipDB(t, member), nk, string(payload))
		return nk.queries, err
	}
	for _, query := range privateMatchQueries {
		queries, err := ask(query, false)
		requirePermissionDenied(t, err, query)
		require.Empty(t, queries, "%s: searched all the same", query)

		queries, err = ask(query, true)
		require.NoError(t, err, "with the access: %s", query)
		require.Equal(t, []string{query}, queries)
	}
	for _, query := range openMatchQueries {
		want := query
		if want == "" {
			want = "*"
		}
		for _, member := range []bool{false, true} {
			queries, err := ask(query, member)
			require.NoError(t, err, query)
			require.Equal(t, []string{want}, queries)
		}
	}
}

// The listing's own hook: GET /v2/match.
func TestBeforeListMatchesHook_AddressSearchNeedsPrivateDataAccess(t *testing.T) {
	ask := func(in *api.ListMatchesRequest, member bool) (*api.ListMatchesRequest, error) {
		return BeforeListMatchesHook(matchRPCContext(uuid.Must(uuid.NewV4()).String()), nil, openStubMembershipDB(t, member), nil, in)
	}
	for _, query := range privateMatchQueries {
		_, err := ask(&api.ListMatchesRequest{Query: wrapperspb.String(query)}, false)
		requirePermissionDenied(t, err, query)

		out, err := ask(&api.ListMatchesRequest{Query: wrapperspb.String(query)}, true)
		require.NoError(t, err, "with the access: %s", query)
		require.Equal(t, query, out.GetQuery().GetValue())
	}

	// A label filter compares the whole label, address and all.
	_, err := ask(&api.ListMatchesRequest{Label: wrapperspb.String("{}")}, false)
	requirePermissionDenied(t, err, "label filter")
	_, err = ask(&api.ListMatchesRequest{Label: wrapperspb.String("{}")}, true)
	require.NoError(t, err)

	// Every other request goes on as it came.
	requests := []*api.ListMatchesRequest{
		{},
		{Label: wrapperspb.String("")},
		{Limit: wrapperspb.Int32(100), Authoritative: wrapperspb.Bool(true), MinSize: wrapperspb.Int32(1), MaxSize: wrapperspb.Int32(16)},
		{Limit: wrapperspb.Int32(1000)},
	}
	for _, query := range openMatchQueries {
		requests = append(requests, &api.ListMatchesRequest{Query: wrapperspb.String(query)})
	}
	for _, in := range requests {
		want := in.String()
		out, err := ask(in, false)
		require.NoError(t, err, want)
		require.Same(t, in, out)
		require.Equal(t, want, out.String())
	}
}
