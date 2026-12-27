package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

// BreakAlternatesRPCRequest represents the request payload for breaking alternate account associations.
type BreakAlternatesRPCRequest struct {
	UserID1 string `json:"user_id_1"` // First user ID (UUID)
	UserID2 string `json:"user_id_2"` // Second user ID (UUID)
	Undo    bool   `json:"undo"`      // Take back an earlier unlink instead
}

// BreakAlternatesRPCResponse represents the response payload for breaking alternate account associations.
type BreakAlternatesRPCResponse struct {
	Success        bool   `json:"success"`
	PrimaryUserID  string `json:"primary_user_id"`
	OtherUserID    string `json:"other_user_id"`
	Message        string `json:"message"`
	OperatorUserID string `json:"operator_user_id"`
}

func (r BreakAlternatesRPCResponse) String() string {
	data, err := json.Marshal(r)
	if err != nil {
		// Should never happen with well-formed struct, but handle gracefully
		return `{"success":false,"message":"Internal error: failed to marshal response"}`
	}
	return string(data)
}

// BreakAlternatesRPC handles breaking alternate account associations between two users.
// The two stay unlinked at later logins, whatever they share, until it is undone. Undoing
// lets the next login of either account find the link again.
// This RPC is restricted to Global Operators only (enforced by middleware).
func BreakAlternatesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	// Parse the request
	request := BreakAlternatesRPCRequest{}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError(fmt.Sprintf("Error unmarshalling request: %s", err.Error()), StatusInvalidArgument)
	}

	callerUserID, _ := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if callerUserID == "" {
		return "", runtime.NewError("unauthorized", StatusUnauthenticated)
	}

	// Validate user IDs
	if request.UserID1 == "" || request.UserID2 == "" {
		return "", runtime.NewError("Both user_id_1 and user_id_2 are required", StatusInvalidArgument)
	}

	// Ensure UUIDs are valid
	uid1, err := uuid.FromString(request.UserID1)
	if err != nil {
		return "", runtime.NewError(fmt.Sprintf("Invalid user_id_1: %s", err.Error()), StatusInvalidArgument)
	}
	uid2, err := uuid.FromString(request.UserID2)
	if err != nil {
		return "", runtime.NewError(fmt.Sprintf("Invalid user_id_2: %s", err.Error()), StatusInvalidArgument)
	}
	// The links are keyed by the canonical form.
	request.UserID1, request.UserID2 = uid1.String(), uid2.String()

	// Ensure the two user IDs are different
	if request.UserID1 == request.UserID2 {
		return "", runtime.NewError("user_id_1 and user_id_2 must be different", StatusInvalidArgument)
	}

	// Load login histories for both users
	history1 := NewLoginHistory(request.UserID1)
	if err := StorableRead(ctx, nk, request.UserID1, history1, false); err != nil {
		return "", runtime.NewError(fmt.Sprintf("Failed to load login history for user_id_1: %s", err.Error()), StatusNotFound)
	}

	history2 := NewLoginHistory(request.UserID2)
	if err := StorableRead(ctx, nk, request.UserID2, history2, false); err != nil {
		return "", runtime.NewError(fmt.Sprintf("Failed to load login history for user_id_2: %s", err.Error()), StatusNotFound)
	}

	// Determine which account is the primary (most recent login)
	lastSeen1 := history1.LastSeen()
	lastSeen2 := history2.LastSeen()

	var primaryUserID, otherUserID string
	var primaryHistory, otherHistory *LoginHistory

	if lastSeen1.After(lastSeen2) {
		primaryUserID = request.UserID1
		otherUserID = request.UserID2
		primaryHistory = history1
		otherHistory = history2
	} else {
		primaryUserID = request.UserID2
		otherUserID = request.UserID1
		primaryHistory = history2
		otherHistory = history1
	}

	// Check if they are actually alternates
	_, found1 := primaryHistory.AlternateMatches[otherUserID]
	_, found2 := otherHistory.AlternateMatches[primaryUserID]

	message := "Alternate account association successfully broken"
	if request.Undo {
		if !primaryHistory.unlinkedFrom(otherHistory) {
			return BreakAlternatesRPCResponse{
				Success:        true,
				PrimaryUserID:  primaryUserID,
				OtherUserID:    otherUserID,
				Message:        "The two accounts are not unlinked",
				OperatorUserID: callerUserID,
			}.String(), nil
		}
		delete(primaryHistory.UnlinkedAlternates, otherUserID)
		delete(otherHistory.UnlinkedAlternates, primaryUserID)
		message = "Unlink undone; the accounts are linked again at the next login if they still match"
	} else if !found1 && !found2 {
		logger.WithFields(map[string]interface{}{
			"operator_user_id": callerUserID,
			"user_id_1":        request.UserID1,
			"user_id_2":        request.UserID2,
		}).Info("No alternate association found between users")

		return BreakAlternatesRPCResponse{
			Success:        true,
			PrimaryUserID:  primaryUserID,
			OtherUserID:    otherUserID,
			Message:        "No alternate association found between the two accounts",
			OperatorUserID: callerUserID,
		}.String(), nil
	}

	if !request.Undo {
		now := time.Now().UTC()
		primaryHistory.unlinkAlternate(otherUserID, now)
		otherHistory.unlinkAlternate(primaryUserID, now)
	}

	// Save both login histories atomically using batch storage write
	primaryMeta := primaryHistory.StorageMeta()
	primaryMeta.UserID = primaryUserID
	primaryData, err := json.Marshal(primaryHistory)
	if err != nil {
		return "", runtime.NewError(fmt.Sprintf("Failed to marshal primary user history: %s", err.Error()), StatusInternalError)
	}

	otherMeta := otherHistory.StorageMeta()
	otherMeta.UserID = otherUserID
	otherData, err := json.Marshal(otherHistory)
	if err != nil {
		return "", runtime.NewError(fmt.Sprintf("Failed to marshal other user history: %s", err.Error()), StatusInternalError)
	}

	// Perform atomic batch write of both histories
	acks, err := nk.StorageWrite(ctx, []*runtime.StorageWrite{
		{
			Collection:      primaryMeta.Collection,
			Key:             primaryMeta.Key,
			UserID:          primaryMeta.UserID,
			Value:           string(primaryData),
			Version:         primaryMeta.Version,
			PermissionRead:  primaryMeta.PermissionRead,
			PermissionWrite: primaryMeta.PermissionWrite,
		},
		{
			Collection:      otherMeta.Collection,
			Key:             otherMeta.Key,
			UserID:          otherMeta.UserID,
			Value:           string(otherData),
			Version:         otherMeta.Version,
			PermissionRead:  otherMeta.PermissionRead,
			PermissionWrite: otherMeta.PermissionWrite,
		},
	})
	if err != nil {
		return "", runtime.NewError(fmt.Sprintf("Failed to save login histories: %s", err.Error()), StatusInternalError)
	}

	// Update the versions from the acknowledgments
	if len(acks) >= 2 {
		primaryMeta.Version = acks[0].GetVersion()
		primaryHistory.SetStorageMeta(primaryMeta)
		otherMeta.Version = acks[1].GetVersion()
		otherHistory.SetStorageMeta(otherMeta)
	}

	logger.WithFields(map[string]interface{}{
		"operator_user_id": callerUserID,
		"primary_user_id":  primaryUserID,
		"other_user_id":    otherUserID,
		"undo":             request.Undo,
	}).Info("Alternate account association changed")

	sendRPCAuditMessage(ctx, logger, nk, "account/break_alternates", "", callerUserID,
		fmt.Sprintf("user_id_1=%s user_id_2=%s undo=%t", request.UserID1, request.UserID2, request.Undo))

	return BreakAlternatesRPCResponse{
		Success:        true,
		PrimaryUserID:  primaryUserID,
		OtherUserID:    otherUserID,
		Message:        message,
		OperatorUserID: callerUserID,
	}.String(), nil
}
