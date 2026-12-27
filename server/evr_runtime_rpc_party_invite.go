package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// PartyInviteRPC (party/invite) invites a user to the caller's in-game (SNS) party, the party the
// game's tablet shows, exactly as the tablet's own invite does (snsPartyInvite): the target's game
// client is sent SNSPartyInviteNotify and accepts it in game.
//
// It is for a client that sends the invite over REST with the player's Bearer token (EVR-Runtime's
// friends panel), so the caller is a user, not a game session. The invite is sent from the caller's
// logged-in game session (gameSessionInSNSParty). The storage-backed party/* RPCs are a different
// party (the website's) and are not touched.
//
// Request {"user_id": "<target nakama user id>"}, response {"ok":true}. Errors:
//   - InvalidArgument: no or malformed user_id, or the caller's own id;
//   - FailedPrecondition "not_in_game": the caller has no logged-in game session;
//   - FailedPrecondition "not_in_party": the caller's game client is in no in-game party yet;
//   - FailedPrecondition "target_offline": the target has no logged-in game session to show it.
func PartyInviteRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", StatusUnauthenticated)
	}
	var req struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("user_id is required", StatusInvalidArgument)
	}
	target := uuid.FromStringOrNil(req.UserID)
	if target.IsNil() {
		return "", runtime.NewError("user_id is required", StatusInvalidArgument)
	}
	if target.String() == userID {
		return "", runtime.NewError("cannot invite yourself", StatusInvalidArgument)
	}
	goNK, ok := nk.(*RuntimeGoNakamaModule)
	if !ok || goNK.sessionRegistry == nil {
		return "", runtime.NewError("party invites are unavailable", StatusUnavailable)
	}

	session, params, partyUUID, inGame := gameSessionInSNSParty(nk, goNK.sessionRegistry, uuid.FromStringOrNil(userID))
	if session == nil {
		if inGame {
			return "", runtime.NewError("not_in_party", StatusFailedPrecondition)
		}
		return "", runtime.NewError("not_in_game", StatusFailedPrecondition)
	}
	if len(gameLoginSessions(nk, goNK.sessionRegistry, target)) == 0 {
		return "", runtime.NewError("target_offline", StatusFailedPrecondition)
	}

	session.evrPipeline.snsPartyInvite(ctx, RuntimeLoggerToZapLogger(logger), session, params, partyUUID, target)
	logger.WithFields(map[string]any{"uid": userID, "target_uid": target.String(), "party_id": partyUUID.String()}).Info("Party invite sent over RPC")
	return `{"ok":true}`, nil
}

// gameLoginSessions is the user's logged-in game client sessions (their login service presence) on
// this node that have the game pipeline.
func gameLoginSessions(nk runtime.NakamaModule, registry SessionRegistry, userID uuid.UUID) []*sessionWS {
	presences, err := nk.StreamUserList(StreamModeService, userID.String(), "", StreamLabelLoginService, false, true)
	if err != nil {
		return nil
	}
	var out []*sessionWS
	for _, presence := range presences {
		if presence.GetUserId() != userID.String() {
			continue
		}
		ws, ok := registry.Get(uuid.FromStringOrNil(presence.GetSessionId())).(*sessionWS)
		if !ok || ws == nil || ws.evrPipeline == nil {
			continue
		}
		out = append(out, ws)
	}
	return out
}

// gameSessionInSNSParty is the user's game login session that is in an in-game (SNS) party, with its
// parameters and party, or a nil session when there is none; inGame reports whether the user has a
// game session at all.
func gameSessionInSNSParty(nk runtime.NakamaModule, registry SessionRegistry, userID uuid.UUID) (session *sessionWS, params *SessionParameters, partyUUID uuid.UUID, inGame bool) {
	for _, ws := range gameLoginSessions(nk, registry, userID) {
		inGame = true
		p, ok := LoadParams(ws.Context())
		if !ok || p.currentSNSPartyID == 0 {
			continue
		}
		if id := ws.evrPipeline.snsPartyUUID(p); !id.IsNil() {
			return ws, p, id, true
		}
	}
	return nil, nil, uuid.Nil, inGame
}
