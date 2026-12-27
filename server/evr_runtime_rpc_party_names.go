package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"

	"github.com/heroiclabs/nakama-common/runtime"
)

// SNSPartyMaxSize is the size of an in-game (SNS) party: the game's member JSON array holds 10
// (EVR-Runtime party_rules.h kMaxMembers), and a party of 10 fills a 4v4 arena match with 2
// spectators (partyRolePlan).
const SNSPartyMaxSize = 10

// partyNamesMaxIDs bounds one party/names request: a party's members and the invites a player holds.
const partyNamesMaxIDs = 32

// PartyNamesRPC (party/names) gives the names the tablet's PARTY tab shows for account ids: the
// SNS party messages carry account (Discord) ids, never names. EVR-Runtime asks for its party's
// members and invite senders.
//
// Request {"ids":["<account id>", ...]}, response {"names":{"<account id>":"<name>"}}. An id with no
// account is left out. InvalidArgument when ids is missing or longer than partyNamesMaxIDs.
func PartyNamesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	if userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string); !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", StatusUnauthenticated)
	}
	ids, err := parsePartyNameIDs(payload)
	if err != nil {
		return "", err
	}
	names := map[string]string{}
	if len(ids) > 0 {
		rows, err := db.QueryContext(ctx, "SELECT custom_id, display_name, username FROM users WHERE custom_id = ANY($1::text[])", ids)
		if err != nil {
			logger.WithField("error", err).Warn("party/names lookup failed")
			return "", runtime.NewError("lookup failed", StatusInternalError)
		}
		defer rows.Close()
		for rows.Next() {
			var customID string
			var display, username sql.NullString
			if err := rows.Scan(&customID, &display, &username); err != nil {
				continue
			}
			names[customID] = partyDisplayName(display.String, username.String)
		}
	}
	out, _ := json.Marshal(map[string]any{"names": names})
	return string(out), nil
}

// parsePartyNameIDs reads the request's ids: decimal account ids, duplicates dropped.
func parsePartyNameIDs(payload string) ([]string, error) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal([]byte(payload), &req); err != nil || req.IDs == nil {
		return nil, runtime.NewError("ids is required", StatusInvalidArgument)
	}
	if len(req.IDs) > partyNamesMaxIDs {
		return nil, runtime.NewError("too many ids", StatusInvalidArgument)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, id := range req.IDs {
		if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// partyDisplayName is the name shown for a member: the display name, else the username.
func partyDisplayName(display, username string) string {
	if display != "" {
		return display
	}
	return username
}
