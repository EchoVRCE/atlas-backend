package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"google.golang.org/grpc/status"
)

type AccountUnlinkDeviceRPCRequest struct {
	UserID   string `json:"user_id"` // The account the device is on; the caller's own when empty
	DeviceID string `json:"device_id"`
}

type AccountUnlinkDeviceRPCResponse struct {
	Success bool `json:"success"`
}

// AccountUnlinkDeviceRPC unlinks a headset from the caller's own account, or, for a global operator, from any account:
// /unlink-headset for a client that holds a session and not the console's login. As in the console's call, a device
// that is not on the account, or is the last identifier it has, is refused (nk.UnlinkDevice).
func AccountUnlinkDeviceRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	callerID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || callerID == "" {
		return "", runtime.NewError("No user ID in context", StatusUnauthenticated)
	}

	request := AccountUnlinkDeviceRPCRequest{}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return "", runtime.NewError("Error unmarshalling request: "+err.Error(), StatusInvalidArgument)
	}

	if request.UserID == "" {
		request.UserID = callerID
	}
	if request.UserID != callerID {
		var isGlobalOperator bool
		if perms := PermissionsFromContext(ctx); perms != nil {
			isGlobalOperator = perms.IsGlobalOperator
		} else {
			var err error
			if isGlobalOperator, err = CheckSystemGroupMembership(ctx, db, callerID, GroupGlobalOperators); err != nil {
				return "", runtime.NewError("Failed to check system group membership", StatusInternalError)
			}
		}
		if !isGlobalOperator {
			return "", runtime.NewError("Only global operators can unlink another user's headset.", StatusPermissionDenied)
		}
	}

	// Only a headset, as in /unlink-headset: a vrml: link has data of its own to take back (UnlinkVRMLAccount).
	if xpid, err := evr.ParseEvrId(request.DeviceID); err != nil || !xpid.IsNotNil() {
		return "", runtime.NewError("Invalid device ID: only a headset can be unlinked here.", StatusInvalidArgument)
	}

	if err := nk.UnlinkDevice(ctx, request.UserID, request.DeviceID); err != nil {
		return "", runtime.NewError(status.Convert(err).Message(), int(status.Code(err)))
	}

	logger.WithFields(map[string]any{
		"caller_user_id": callerID,
		"user_id":        request.UserID,
		"device_id":      request.DeviceID,
	}).Info("Unlinked headset device")

	data, err := json.Marshal(AccountUnlinkDeviceRPCResponse{Success: true})
	if err != nil {
		return "", runtime.NewError("Failed to marshal response", StatusInternalError)
	}
	return string(data), nil
}
