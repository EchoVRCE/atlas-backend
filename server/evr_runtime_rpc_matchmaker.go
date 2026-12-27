package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
)

type MatchmakingPresence struct {
	UserID     string                  `json:"user_id"`
	SessionID  string                  `json:"session_id"`
	Username   string                  `json:"username"`
	Parameters *LobbySessionParameters `json:"parameters"`
}

type MatchmakerStreamRequest struct {
	GroupID string `json:"group_id"`
}

type MatchmakerStreamResponse struct {
	Success   bool                  `json:"success"`
	Presences []MatchmakingPresence `json:"presences"`
}

func (r *MatchmakerStreamResponse) String() string {
	b, _ := json.Marshal(r)
	return string(b)
}

func MatchmakerStreamRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {

	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	sessionID, ok := ctx.Value(runtime.RUNTIME_CTX_SESSION_ID).(string)
	if !ok {
		return "", runtime.NewError("No session ID in context", StatusUnauthenticated)
	}

	request := &MatchmakerStreamRequest{}
	if err := json.Unmarshal([]byte(payload), request); err != nil {
		return "", err
	}

	success, err := nk.StreamUserJoin(StreamModeMatchmaking, request.GroupID, "", "", userID, sessionID, true, false, "")
	if err != nil {
		return "", err
	}

	if !success {
		return "", runtime.NewError("Failed to join matchmaker stream", StatusInternalError)
	}

	presences, err := nk.StreamUserList(StreamModeMatchmaking, request.GroupID, "", "", false, true)
	if err != nil {
		return "", err
	}

	responsePresences := make([]MatchmakingPresence, 0, len(presences))

	for _, presence := range presences {
		var parameters LobbySessionParameters
		if err := json.Unmarshal([]byte(presence.GetStatus()), &parameters); err != nil {
			return "", err
		}

		responsePresences = append(responsePresences, MatchmakingPresence{
			UserID:     presence.GetUserId(),
			SessionID:  presence.GetSessionId(),
			Username:   presence.GetUsername(),
			Parameters: &parameters,
		})
	}

	response := &MatchmakerStreamResponse{
		Success:   true,
		Presences: responsePresences,
	}

	return response.String(), nil
}

type MatchmakerStateResponse struct {
	Stats *api.MatchmakerStats `json:"stats"`
	Index []*MatchmakerExtract `json:"index"`
}

// matchmakerStatePlayerProperties are the string properties a player sees of a ticket they are on. The others name other
// players (blocked_ids, query) or are the record of the player who filed it (has_suspension_history).
var matchmakerStatePlayerProperties = []string{
	"display_name", "game_mode", "group_id", "priority_threshold", "submission_time", "version_lock",
}

// matchmakerExtractsForPlayer returns the tickets userID is on: their own, or their party's, which names every member.
// Each is a copy that names only the caller's own party, and of the other members only the user ID and the name.
func matchmakerExtractsForPlayer(extracts []*MatchmakerExtract, userID string) []*MatchmakerExtract {
	own := make([]*MatchmakerExtract, 0, 1)
	for _, extract := range extracts {
		if !slices.ContainsFunc(extract.Presences, func(p *MatchmakerPresence) bool { return p.UserId == userID }) {
			continue
		}
		e := *extract
		e.Presences = make([]*MatchmakerPresence, 0, len(extract.Presences))
		for _, p := range extract.Presences {
			if p.UserId != userID {
				p = &MatchmakerPresence{UserId: p.UserId, Username: p.Username}
			}
			e.Presences = append(e.Presences, p)
		}
		e.Query = ""
		e.StringProperties = make(map[string]string, len(matchmakerStatePlayerProperties))
		for _, k := range matchmakerStatePlayerProperties {
			if v, ok := extract.StringProperties[k]; ok {
				e.StringProperties[k] = v
			}
		}
		// The latencies are keyed by the game server host's encoded address, and a party's ticket has its leader's.
		e.NumericProperties = make(map[string]float64, len(extract.NumericProperties))
		for k, v := range extract.NumericProperties {
			if !strings.HasPrefix(k, RTTPropertyPrefix) {
				e.NumericProperties[k] = v
			}
		}
		own = append(own, &e)
	}
	return own
}

// MatchmakerStateRPC returns the matchmaker's counters and its tickets: every ticket to a global operator, to anyone
// else only the tickets they are on (matchmakerExtractsForPlayer).
func MatchmakerStateRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {

	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	var isGlobalOperator bool
	if perms := PermissionsFromContext(ctx); perms != nil {
		isGlobalOperator = perms.IsGlobalOperator
	} else {
		var err error
		if isGlobalOperator, err = CheckSystemGroupMembership(ctx, db, userID, GroupGlobalOperators); err != nil {
			return "", runtime.NewError("Failed to check system group membership", StatusInternalError)
		}
	}

	matchmaker := globalMatchmaker.Load()
	if matchmaker == nil {
		return "", runtime.NewError("Matchmaker not initialized", StatusInternalError)
	}

	response := MatchmakerStateResponse{
		Stats: matchmaker.GetStats(),
		Index: matchmaker.Extract(),
	}
	if !isGlobalOperator {
		response.Index = matchmakerExtractsForPlayer(response.Index, userID)
	}

	data, err := json.Marshal(response)
	if err != nil {
		return "", err
	}

	return string(data), nil
}

type BuildMatchRequest struct {
	Entries []*MatchmakerEntry `json:"entries"`
}

type BuildMatchResponse struct {
	Label json.RawMessage `json:"label"`
}

func BuildMatchRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	_nk := nk.(*RuntimeGoNakamaModule)

	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	logger.WithFields(map[string]any{
		"user_id": userID,
	}).Debug("Creating match via RPC")

	request := &BuildMatchRequest{}
	if err := json.Unmarshal([]byte(payload), request); err != nil {
		return "", err
	}

	lobbyBuilder := NewLobbyBuilder(RuntimeLoggerToZapLogger(logger), nk, _nk.sessionRegistry, _nk.matchRegistry, _nk.tracker, _nk.metrics)

	matchID, err := lobbyBuilder.buildMatch(lobbyBuilder.logger, request.Entries)
	if err != nil {
		return "", err
	}

	match, err := nk.MatchGet(ctx, matchID.String())
	if err != nil {
		return "", err
	}
	if match == nil {
		return "", runtime.NewError("match not found", StatusNotFound)
	}

	response := BuildMatchResponse{
		Label: []byte(match.GetLabel().GetValue()),
	}

	data, err := json.Marshal(response)
	if err != nil {
		return "", err
	}

	return string(data), nil
}
