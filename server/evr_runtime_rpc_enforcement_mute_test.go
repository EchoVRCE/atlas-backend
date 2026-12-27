package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type rpcFunc = func(context.Context, runtime.Logger, runtime.NakamaModule, string) (string, error)

func muteRPC(ctx context.Context, l runtime.Logger, nk runtime.NakamaModule, p string) (string, error) {
	return EnforcementMuteRPC(ctx, l, nil, nk, p)
}

func mutesRPC(ctx context.Context, l runtime.Logger, nk runtime.NakamaModule, p string) (string, error) {
	return EnforcementMutesRPC(ctx, l, nil, nk, p)
}

// callMuteRPC calls the RPC as the portal's moderator, who is a global operator or nobody in particular.
func (p *portal) callMuteRPC(rpc rpcFunc, operator bool, payload string) (string, error) {
	ctx := WithUserPermissions(context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, p.modID), &UserPermissions{IsGlobalOperator: operator}) //nolint:staticcheck // runtime context keys are strings
	return rpc(ctx, NewRuntimeGoLogger(zap.NewNop()), &noticeNK{p.nk, p.guildGroupRegistry}, payload)
}

func (p *portal) mutePlayerRPC(groupID, duration, reason string) EnforcementMuteResponse {
	p.t.Helper()
	out, err := p.callMuteRPC(muteRPC, true, fmt.Sprintf(`{"group_id":%q,"target_user_id":%q,"duration":%q,"reason":%q}`, groupID, strings.ToUpper(p.targetID), duration, reason))
	require.NoError(p.t, err)
	var r EnforcementMuteResponse
	require.NoError(p.t, json.Unmarshal([]byte(out), &r))
	return r
}

func (p *portal) listMutesRPC(groupID string) string {
	p.t.Helper()
	out, err := p.callMuteRPC(mutesRPC, true, fmt.Sprintf(`{"group_id":%q,"target_user_id":%q}`, groupID, p.targetID))
	require.NoError(p.t, err)
	return out
}

func TestEnforcementMuteRPC(t *testing.T) {
	p, _ := newPortal(t)
	require.JSONEq(t, `{"mutes":[]}`, p.listMutesRPC(p.groupA))

	r := p.mutePlayerRPC(p.groupA, "60m", " being\nloud ")
	require.True(t, r.Muted)
	require.InDelta(t, time.Now().Add(time.Hour).Unix(), r.ExpiresAt, 5)
	require.JSONEq(t, fmt.Sprintf(`{"mutes":[{"reason":"being loud","expires_at":%d,"allow_private":false}]}`, r.ExpiresAt), p.listMutesRPC(p.groupA))
	require.JSONEq(t, `{"mutes":[]}`, p.listMutesRPC(p.groupB), "another guild's mute stays there")
	require.Len(t, p.sent["audit-A"], 1)
	require.Contains(t, p.sent["audit-A"][0].Content, "enforcement/mute")
	require.Len(t, p.sent["notice-A"], 1)
	e := p.sent["notice-A"][0].Embeds[0]
	require.Equal(t, "Server Mute", e.Title)
	require.Contains(t, e.Description, "<@!1002>")
	require.Contains(t, e.Fields[0].Value, "by <@!1001>")
	require.Contains(t, e.Fields[0].Value, "`being loud`")

	// A second mute replaces the first.
	r = p.mutePlayerRPC(p.groupA, "2h", "")
	require.JSONEq(t, fmt.Sprintf(`{"mutes":[{"reason":"","expires_at":%d,"allow_private":false}]}`, r.ExpiresAt), p.listMutesRPC(p.groupA))

	require.Equal(t, EnforcementMuteResponse{Lifted: 1}, p.mutePlayerRPC(p.groupA, "0", "appealed"))
	require.JSONEq(t, `{"mutes":[]}`, p.listMutesRPC(p.groupA))
	require.Equal(t, "Lifted Server Mute", p.sent["notice-A"][2].Embeds[0].Title)

	require.Equal(t, EnforcementMuteResponse{}, p.mutePlayerRPC(p.groupA, "0", ""))
	require.Len(t, p.sent["notice-A"], 3, "nothing was lifted")
	require.Empty(t, p.sent["notice-B"])
	require.Empty(t, p.sent["audit-B"])
}

func TestEnforcementMuteRPCRefusals(t *testing.T) {
	p, _ := newPortal(t)
	request := func(group, target, duration, reason string) string {
		return fmt.Sprintf(`{"group_id":%q,"target_user_id":%q,"duration":%q,"reason":%q}`, group, target, duration, reason)
	}
	for name, tt := range map[string]struct {
		payload  string
		operator bool
		code     int
	}{
		"not an enforcer":  {request(p.groupB, p.targetID, "1h", ""), false, StatusPermissionDenied},
		"no guild":         {request("", p.targetID, "1h", ""), true, StatusInvalidArgument},
		"no target":        {request(p.groupA, "", "1h", ""), true, StatusInvalidArgument},
		"no duration":      {request(p.groupA, p.targetID, "", ""), true, StatusInvalidArgument},
		"too long a mute":  {request(p.groupA, p.targetID, "31d", ""), true, StatusInvalidArgument},
		"too long a cause": {request(p.groupA, p.targetID, "1h", strings.Repeat("é", serverMuteReasonMaxLen+1)), true, StatusInvalidArgument},
		"not JSON":         {"{", true, StatusInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := p.callMuteRPC(muteRPC, tt.operator, tt.payload)
			code, msg := rpcCode(t, err)
			require.Equal(t, tt.code, code)
			require.NotEmpty(t, msg)
		})
	}
	_, err := p.callMuteRPC(mutesRPC, false, request(p.groupB, p.targetID, "", ""))
	code, _ := rpcCode(t, err)
	require.Equal(t, StatusPermissionDenied, code)
	require.Empty(t, p.sent)
	require.JSONEq(t, `{"mutes":[]}`, p.listMutesRPC(p.groupA))

	// The limit counts characters, not bytes.
	require.True(t, p.mutePlayerRPC(p.groupA, "30d", strings.Repeat("é", serverMuteReasonMaxLen)).Muted)
}

func TestServerMuteLiveCounts(t *testing.T) {
	applied, unsupported := (&serverMuteOutcome{Matches: []serverMuteMatchResult{
		{Supported: true, EntrantSent: 1}, {Supported: true}, {}, {OtherGuild: true}, {OtherGuild: true, Supported: true, EntrantSent: 1},
	}}).liveCounts()
	require.Equal(t, 1, applied)
	require.Equal(t, 1, unsupported)
}

// allocateNK is a guild's game server, which keeps the settings it is prepared with.
type allocateNK struct {
	*noticeNK
	settings MatchSettings
	prepared int
}

func (n *allocateNK) MatchSignal(_ context.Context, id string, data string) (string, error) {
	var envelope SignalEnvelope
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		return "", err
	}
	if err := json.Unmarshal(envelope.Payload, &n.settings); err != nil {
		return "", err
	}
	n.prepared++
	label, err := json.Marshal(n.labels[MatchIDFromStringOrNil(id)])
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(SignalResponse{Success: true, Payload: string(label)})
	return string(out), err
}

// match/allocate passes its optional description to the match, and refuses one that is too long before preparing anything.
func TestAllocateMatchRPCDescription(t *testing.T) {
	p, _ := newPortal(t)
	groupID := uuid.FromStringOrNil(p.groupA)
	matchID := MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"}
	p.nk.labels[matchID] = &MatchLabel{ID: matchID, GroupID: &groupID, GameServer: &GameServerPresence{GroupIDs: []uuid.UUID{groupID}}}
	nk := &allocateNK{noticeNK: &noticeNK{p.nk, p.guildGroupRegistry}}
	allocate := func(description string) error {
		ctx := WithUserPermissions(context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, p.modID), &UserPermissions{IsGlobalOperator: true}) //nolint:staticcheck // runtime context keys are strings
		_, err := AllocateMatchRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), nil, nk,
			fmt.Sprintf(`{"group_id":%q,"mode":"echo_arena_private","region":%q%s}`, p.groupA, matchID.String(), description))
		return err
	}
	longest := strings.Repeat("é", matchDescriptionMaxLen)

	code, _ := rpcCode(t, allocate(fmt.Sprintf(`,"description":%q`, longest+"é")))
	require.Equal(t, StatusInvalidArgument, code)
	require.Zero(t, nk.prepared)

	require.NoError(t, allocate(fmt.Sprintf(`,"description":" %s "`, longest)))
	require.Equal(t, longest, nk.settings.Description)

	require.NoError(t, allocate(""))
	require.Empty(t, nk.settings.Description)
	require.Equal(t, 2, nk.prepared)
}
