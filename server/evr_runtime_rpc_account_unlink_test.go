package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
)

func unlinkTestNK(t *testing.T) (*sql.DB, *RuntimeGoNakamaModule) {
	t.Helper()
	db := NewDB(t)
	t.Cleanup(func() { _ = db.Close() })
	return db, NewRuntimeGoNakamaModule(loggerForTest(t), db, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

// unlinkTestAccount is a new account with n headsets, and with a Discord ID (the custom ID) when discord is set.
func unlinkTestAccount(t *testing.T, db *sql.DB, nk runtime.NakamaModule, n int, discord bool) (userID string, devices []string) {
	t.Helper()
	uid := uuid.Must(uuid.NewV4())
	InsertUser(t, db, uid)
	if discord {
		if _, err := db.Exec("UPDATE users SET custom_id = $2 WHERE id = $1", uid, uid.String()); err != nil {
			t.Fatalf("set custom id: %v", err)
		}
	}
	for range n {
		device := fmt.Sprintf("OVR-ORG-%d", 1_000_000_000_000+rand.Int64N(1_000_000_000_000))
		if err := nk.LinkDevice(context.Background(), uid.String(), device); err != nil {
			t.Fatalf("link device: %v", err)
		}
		devices = append(devices, device)
	}
	return uid.String(), devices
}

func unlinkTestDevices(t *testing.T, db *sql.DB, userID string) []string {
	t.Helper()
	rows, err := db.Query("SELECT id FROM user_device WHERE user_id = $1", userID)
	if err != nil {
		t.Fatalf("read devices: %v", err)
	}
	defer rows.Close()
	var devices []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("read devices: %v", err)
		}
		devices = append(devices, id)
	}
	return devices
}

func unlinkTestCall(t *testing.T, db *sql.DB, nk runtime.NakamaModule, callerID string, operator bool, userID, deviceID string) (string, int) {
	t.Helper()
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, callerID)
	ctx = WithUserPermissions(ctx, &UserPermissions{IsGlobalOperator: operator})
	payload := fmt.Sprintf(`{"device_id":%q}`, deviceID)
	if userID != "" {
		payload = fmt.Sprintf(`{"user_id":%q,"device_id":%q}`, userID, deviceID)
	}
	out, err := AccountUnlinkDeviceRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), db, nk, payload)
	if err == nil {
		return out, 0
	}
	var rerr *runtime.Error
	if !errors.As(err, &rerr) {
		t.Fatalf("not a runtime error, so the caller would see an internal error: %v", err)
	}
	return out, rerr.Code
}

func TestAccountUnlinkDeviceRPC_Own(t *testing.T) {
	db, nk := unlinkTestNK(t)
	user, devices := unlinkTestAccount(t, db, nk, 3, false)

	if out, code := unlinkTestCall(t, db, nk, user, false, "", devices[0]); code != 0 || out != `{"success":true}` {
		t.Errorf("unlink from my own account: %q, code %d", out, code)
	}
	if out, code := unlinkTestCall(t, db, nk, user, false, user, devices[1]); code != 0 || out != `{"success":true}` {
		t.Errorf("unlink from my own account, named: %q, code %d", out, code)
	}
	if got := unlinkTestDevices(t, db, user); !slices.Equal(got, devices[2:]) {
		t.Errorf("devices left = %v, want %v", got, devices[2:])
	}
}

func TestAccountUnlinkDeviceRPC_AnotherAccountIsRefused(t *testing.T) {
	db, nk := unlinkTestNK(t)
	user, devices := unlinkTestAccount(t, db, nk, 2, true)
	stranger, _ := unlinkTestAccount(t, db, nk, 2, true)

	if _, code := unlinkTestCall(t, db, nk, stranger, false, user, devices[0]); code != StatusPermissionDenied {
		t.Errorf("a stranger naming the account got code %d, want %d", code, StatusPermissionDenied)
	}
	// The same device asked for as the stranger's own is not on the stranger's account.
	if _, code := unlinkTestCall(t, db, nk, stranger, false, "", devices[0]); code != StatusPermissionDenied {
		t.Errorf("a stranger naming the device got code %d, want %d", code, StatusPermissionDenied)
	}
	if got := unlinkTestDevices(t, db, user); len(got) != 2 {
		t.Errorf("devices left = %v, want both", got)
	}
}

func TestAccountUnlinkDeviceRPC_Operator(t *testing.T) {
	db, nk := unlinkTestNK(t)
	user, devices := unlinkTestAccount(t, db, nk, 1, true)
	operator, own := unlinkTestAccount(t, db, nk, 1, true)

	// The account's only headset: it still has its Discord ID, so this is not its last identifier.
	if out, code := unlinkTestCall(t, db, nk, operator, true, user, devices[0]); code != 0 || out != `{"success":true}` {
		t.Errorf("an operator's unlink: %q, code %d", out, code)
	}
	if got := unlinkTestDevices(t, db, user); len(got) != 0 {
		t.Errorf("devices left = %v, want none", got)
	}
	if got := unlinkTestDevices(t, db, operator); !slices.Equal(got, own) {
		t.Errorf("the operator's own devices = %v, want %v", got, own)
	}
}

func TestAccountUnlinkDeviceRPC_UnknownDevice(t *testing.T) {
	db, nk := unlinkTestNK(t)
	user, devices := unlinkTestAccount(t, db, nk, 1, true)
	operator, _ := unlinkTestAccount(t, db, nk, 1, true)

	for _, tc := range []struct {
		name, caller, user, device string
		want                       int
	}{
		{"mine, on no account", user, "", "OVR-ORG-7", StatusPermissionDenied},
		{"an operator's, on no account", operator, user, "OVR-ORG-7", StatusPermissionDenied},
		{"a VRML link", user, "", "vrml:abcdefgh", StatusInvalidArgument},
		{"a VRML link that ends like a headset", user, "", "vrml:abcdefgh-1234", StatusInvalidArgument},
		{"a GitHub link", user, "", "github:12345678", StatusInvalidArgument},
		{"none", user, "", "", StatusInvalidArgument},
	} {
		if _, code := unlinkTestCall(t, db, nk, tc.caller, tc.caller == operator, tc.user, tc.device); code != tc.want {
			t.Errorf("%s: code %d, want %d", tc.name, code, tc.want)
		}
	}
	if got := unlinkTestDevices(t, db, user); !slices.Equal(got, devices) {
		t.Errorf("devices left = %v, want %v", got, devices)
	}
}

func TestAccountUnlinkDeviceRPC_LastIdentifierIsRefused(t *testing.T) {
	db, nk := unlinkTestNK(t)
	user, devices := unlinkTestAccount(t, db, nk, 1, false)
	operator, _ := unlinkTestAccount(t, db, nk, 1, true)

	if _, code := unlinkTestCall(t, db, nk, user, false, "", devices[0]); code != StatusPermissionDenied {
		t.Errorf("my last identifier: code %d, want %d", code, StatusPermissionDenied)
	}
	if _, code := unlinkTestCall(t, db, nk, operator, true, user, devices[0]); code != StatusPermissionDenied {
		t.Errorf("an operator, the last identifier: code %d, want %d", code, StatusPermissionDenied)
	}
	if got := unlinkTestDevices(t, db, user); !slices.Equal(got, devices) {
		t.Errorf("devices left = %v, want %v", got, devices)
	}
}

func TestAccountUnlinkDeviceRPC_NoSessionRefused(t *testing.T) {
	logger := NewRuntimeGoLogger(loggerForTest(t))
	var registered *RPCRegistration
	for _, r := range buildEVRRPCRegistrations(&RPCHandler{}, nil) {
		if r.ID == "account/unlink/device" {
			registered = &r
		}
	}
	if registered == nil || registered.Permission == nil {
		t.Fatal("account/unlink/device is not registered with a permission")
	}
	const payload = `{"user_id":"8d5b8d53-6b1f-4d6c-9d4a-5f1f6f9f6a10","device_id":"OVR-ORG-7"}`
	_, wrapped := WithRPCAuthorization(registered.ID, *registered.Permission, registered.Handler)(context.Background(), logger, nil, nil, payload)
	_, direct := AccountUnlinkDeviceRPC(context.Background(), logger, nil, nil, payload)
	for name, err := range map[string]error{"registered": wrapped, "handler": direct} {
		var rerr *runtime.Error
		if !errors.As(err, &rerr) || rerr.Code != StatusUnauthenticated {
			t.Errorf("%s: a call with no session got %v, want the unauthenticated error", name, err)
		}
	}
}
