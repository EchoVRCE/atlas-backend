package server

import (
	"context"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Declining a tablet invite does not take the player out of their Discord party group. Only accepting an
// invite is using the tablet's party; the hook ProcessRequest calls must leave the group alone on a no.
func TestPartyInvite_DecliningKeepsThePartyGroup(t *testing.T) {
	for _, c := range []struct {
		name  string
		param uint32
		want  string
	}{
		{"declined", 0, "oldcode"},
		{"accepted", 1, tabletPartyGroup},
	} {
		t.Run(c.name, func(t *testing.T) {
			nk := newStorableRaceNK()
			nk.set(tabletGroupTestUser, MatchmakerStorageCollection, MatchmakingConfigStorageKey, `{"group_id":"oldcode"}`)

			applyTabletPartyGroup(context.Background(), zap.NewNop(), nk, uuid.FromStringOrNil(tabletGroupTestUser),
				&evr.SNSPartyRespondToInviteRequest{Param: c.param})

			require.Equal(t, c.want, storedGroup(t, nk))
			group := lobbyGroupNameFromSettings(MatchmakingSettings{LobbyGroupName: storedGroup(t, nk)})
			if c.param == 0 {
				require.Equal(t, "oldcode", group, "the next search is still with the friends of the group")
				_, writes, _ := nk.counts()
				require.Zero(t, writes, "a no writes nothing")
			}
		})
	}
}
