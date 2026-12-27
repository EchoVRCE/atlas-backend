package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type AccountAlternatesRPCRequest struct {
	UserID string `json:"user_id"`
}

type AccountAlternatesRPCResponse struct {
	UserID     string             `json:"user_id"`
	Alternates []AccountAlternate `json:"alternates"`
	Unlinked   []string           `json:"unlinked,omitempty"` // User IDs unlinked with account/break_alternates
}

// AccountAlternate is an account that has logged in with something the player's account has logged in with too.
type AccountAlternate struct {
	UserID   string                  `json:"user_id"`
	Username string                  `json:"username"`
	Matches  []AccountAlternateMatch `json:"matches"`
}

// AccountAlternateMatch is what the two accounts share, as sharedLoginItems names it.
type AccountAlternateMatch struct {
	Items []string `json:"items"`
}

// sharedLoginItems names what accounts share without its value: "IP address 1", "headset ID 2". One value has one name,
// so a reader still sees which accounts share the same thing.
type sharedLoginItems map[string]string

func (s sharedLoginItems) name(item string) string {
	if name, ok := s[item]; ok {
		return name
	}
	kind := "headset serial number"
	if net.ParseIP(item) != nil {
		kind = "IP address"
	} else if xpid, err := evr.ParseEvrId(item); err == nil && xpid.IsNotNil() {
		kind = "headset ID"
	} else if strings.Contains(item, "::") {
		kind = "system profile"
	}
	s[item] = fmt.Sprintf("%s %d", kind, len(s)+1)
	return s[item]
}

// AccountAlternatesRPC returns the accounts suspected to be a player's other accounts, for the player page of the web
// portal. Its registration lets only global operators call it: the bot shows these accounts to nobody else either. The
// login history they come from is not readable by any client and is not shown here: what two accounts share is told by
// its kind.
func AccountAlternatesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	callerID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || callerID == "" {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	request := AccountAlternatesRPCRequest{}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("Error unmarshalling request: "+err.Error(), StatusInvalidArgument)
	}
	if _, err := uuid.FromString(request.UserID); err != nil {
		return "", runtime.NewError("user_id must be a valid user ID", StatusInvalidArgument)
	}

	history := NewLoginHistory(request.UserID)
	if err := StorableRead(ctx, nk, request.UserID, history, false); err != nil && status.Code(err) != codes.NotFound {
		logger.WithField("error", err).Error("Failed to load login history")
		return "", runtime.NewError("Failed to load login history", StatusInternalError)
	}

	alternateIDs := slices.Sorted(maps.Keys(history.AlternateMatches))
	usernames := make(map[string]string, len(alternateIDs))
	if len(alternateIDs) > 0 {
		users, err := nk.UsersGetId(ctx, alternateIDs, nil)
		if err != nil {
			logger.WithField("error", err).Error("Failed to load alternate accounts")
			return "", runtime.NewError("Failed to load alternate accounts", StatusInternalError)
		}
		for _, u := range users {
			usernames[u.GetId()] = u.GetUsername()
		}
	}

	response := AccountAlternatesRPCResponse{UserID: request.UserID, Alternates: make([]AccountAlternate, 0, len(alternateIDs)), Unlinked: slices.Sorted(maps.Keys(history.UnlinkedAlternates))}
	shared := make(sharedLoginItems)
	for _, alternateID := range alternateIDs {
		username, ok := usernames[alternateID]
		if !ok {
			continue // The account is gone.
		}
		alternate := AccountAlternate{UserID: alternateID, Username: username, Matches: make([]AccountAlternateMatch, 0, 1)}
		for _, m := range history.AlternateMatches[alternateID] {
			match := AccountAlternateMatch{Items: make([]string, 0, len(m.Items))}
			for _, item := range m.Items {
				match.Items = append(match.Items, shared.name(item))
			}
			alternate.Matches = append(alternate.Matches, match)
		}
		response.Alternates = append(response.Alternates, alternate)
	}

	logger.WithFields(map[string]any{
		"caller_user_id": callerID,
		"user_id":        request.UserID,
		"alternates":     len(response.Alternates),
	}).Info("Alternate accounts looked up")

	data, err := json.Marshal(response)
	if err != nil {
		return "", runtime.NewError("Failed to marshal response", StatusInternalError)
	}
	return string(data), nil
}
