package server

import (
	"context"
	"math"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type limitMatchRegistry struct {
	MatchRegistry
	running int
	limit   int
}

func (r *limitMatchRegistry) Count() int { return r.running }

func (r *limitMatchRegistry) ListMatches(_ context.Context, limit int, _ *wrapperspb.BoolValue, _ *wrapperspb.StringValue, _, _ *wrapperspb.Int32Value, _, _ *wrapperspb.StringValue) ([]*api.Match, []string, error) {
	r.limit = limit
	return nil, nil, nil
}

// The website counts every game server from one list, so any limit is accepted,
// but the registry is never asked for far more matches than are running.
func TestListMatches_Limit(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxUserIDKey{}, uuid.Must(uuid.NewV4()))
	for _, tc := range []struct {
		limit   int32
		running int
		want    codes.Code
		asked   int
	}{
		{limit: -1, want: codes.InvalidArgument},
		{limit: 0, want: codes.InvalidArgument},
		{limit: 1, running: 240, want: codes.OK, asked: 1},
		{limit: 1000, running: 240, want: codes.OK, asked: 1000},
		{limit: math.MaxInt32, running: 240, want: codes.OK, asked: 1000},
		{limit: math.MaxInt32, running: 2500, want: codes.OK, asked: 2500},
		{limit: 1500, running: 2500, want: codes.OK, asked: 1500},
	} {
		registry := &limitMatchRegistry{running: tc.running}
		s := &ApiServer{logger: zap.NewNop(), runtime: &Runtime{beforeReqFunctions: &RuntimeBeforeReqFunctions{}, afterReqFunctions: &RuntimeAfterReqFunctions{}}, matchRegistry: registry}
		_, err := s.ListMatches(ctx, &api.ListMatchesRequest{Limit: wrapperspb.Int32(tc.limit)})
		if got := status.Code(err); got != tc.want {
			t.Errorf("limit %d: code %v, want %v", tc.limit, got, tc.want)
		}
		if registry.limit != tc.asked {
			t.Errorf("limit %d, %d running: the registry was asked for %d, want %d", tc.limit, tc.running, registry.limit, tc.asked)
		}
	}
}
