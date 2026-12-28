package server

import (
	"context"
	"errors"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// memberLookupNK has one guild with one member, and fails the lookups it is told to.
type memberLookupNK struct {
	*occTestNakamaModule
	guild                             *api.Group
	userGroupsErr, groupsErr, readErr error
}

func (n *memberLookupNK) UserGroupsList(context.Context, string, int, *int, string) ([]*api.UserGroupList_UserGroup, string, error) {
	return []*api.UserGroupList_UserGroup{{Group: n.guild, State: wrapperspb.Int32(2)}}, "", n.userGroupsErr
}

func (n *memberLookupNK) GroupsGetId(context.Context, []string) ([]*api.Group, error) {
	return []*api.Group{n.guild}, n.groupsErr
}

func (n *memberLookupNK) StorageRead(ctx context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	if n.readErr != nil {
		return nil, n.readErr
	}
	return n.occTestNakamaModule.StorageRead(ctx, reads)
}

// The API sends what the hook leaves in the answer, whether it failed or not:
// after a failure there is no match in it.
func TestAfterListMatchesHook_FailsClosed(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{DiscordBotUserID: uuid.Must(uuid.NewV4()).String()})
	label, elsewhere := newLocationTestLabel(t), newLocationTestLabel(t) // public matches in the member's guild and in another
	for _, l := range []*MatchLabel{label, elsewhere} {
		l.GameServer.EndpointID = "" // it is not this test's: the test label has the address in it
	}
	member, host := uuid.Must(uuid.NewV4()).String(), label.GameServer.OperatorID.String()
	failure := errors.New("the database is away")

	list := func(nk memberLookupNK, userID string, vars map[string]string) (*api.MatchList, error) {
		nk.occTestNakamaModule = newOCCTestNakamaModule()
		nk.guild = &api.Group{Id: label.GroupID.String(), LangTag: GuildGroupLangTag, Metadata: "{}"}
		out := &api.MatchList{Matches: matchesOf([]*MatchLabel{label, elsewhere})}
		ctx := context.WithValue(matchRPCContext(userID), runtime.RUNTIME_CTX_VARS, vars) //nolint:staticcheck // nakama runtime ctx keys are plain strings
		err := AfterListMatchesHook(ctx, NewRuntimeGoLogger(zap.NewNop()), nil, &nk, out, &api.ListMatchesRequest{})
		return out, err
	}

	out, err := list(memberLookupNK{userGroupsErr: failure}, member, map[string]string{})
	require.ErrorIs(t, err, failure)
	require.Empty(t, out.Matches, "the user's groups")
	require.NotContains(t, out.String(), testLocServerIP, "the user's groups")

	out, err = list(memberLookupNK{}, member, map[string]string{"int": "{"})
	require.Error(t, err, "unreadable vars")
	require.Empty(t, out.Matches, "unreadable vars")

	// A panic on the way does not leave them there either.
	out = &api.MatchList{Matches: matchesOf([]*MatchLabel{label})}
	require.Panics(t, func() {
		_ = AfterListMatchesHook(matchRPCContext(member), NewRuntimeGoLogger(zap.NewNop()), nil, nil, out, &api.ListMatchesRequest{})
	})
	require.Empty(t, out.Matches, "a panic")

	matchIDs := func(out *api.MatchList) []string {
		ids := make([]string, 0, len(out.Matches))
		for _, match := range out.Matches {
			ids = append(ids, match.MatchId)
		}
		return ids
	}
	here, there := label.ID.String(), elsewhere.ID.String()

	// The guilds' roles say where a player is suspended. Without them he sees nothing of his own guilds but a server he runs.
	for name, nk := range map[string]memberLookupNK{"the guilds": {groupsErr: failure}, "the guilds' roles": {readErr: failure}} {
		for userID, want := range map[string][]string{member: {there}, host: {here, there}} {
			out, err := list(nk, userID, map[string]string{})
			require.NoError(t, err, name)
			require.Equal(t, want, matchIDs(out), name)
			for _, address := range []string{testLocServerIP, "10.0.0.9", testLocPlayerIP, testLocPlayerGeoHash} {
				require.NotContains(t, out.String(), address, name)
			}
		}
	}

	// When nothing fails, each caller sees the matches as before.
	for name, userID := range map[string]string{"member": member, "host": host, "nobody": ""} {
		out, err := list(memberLookupNK{}, userID, map[string]string{})
		require.NoError(t, err, name)
		require.Equal(t, []string{here, there}, matchIDs(out), name)
		require.Contains(t, out.Matches[0].GetLabel().GetValue(), testLocServerRegion, name)
		require.NotContains(t, out.String(), testLocServerIP, name)
	}
}
