package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// link/device reads the session token of its request as every other route does: with one that names no user, or the
// system user, no headset is linked and the link code stays good.
func TestLinkDeviceRPC_ATokenThatNamesNoUserLinksNothing(t *testing.T) {
	e := newSessionVarsEnv(t)
	e.nk.metrics, e.nk.storageIndex = metrics, storageIdx
	player := portalTestUser(t, e.db)
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_ENV, map[string]string{"SESSION_ENCRYPTION_KEY": cfg.GetSession().EncryptionKey}) //nolint:staticcheck

	xpid, err := evr.ParseEvrId(fmt.Sprintf("OVR-ORG-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	tickets, err := LoadLinkTickets(ctx, e.nk)
	if err != nil {
		t.Fatal(err)
	}
	ticket := generateLinkTicket(tickets, *xpid, "192.0.2.1", &evr.LoginProfile{})

	// link is the call with this token and a good link code; it says too whether the code is still good afterwards.
	link := func(token string) (err error, codeIsGood bool) {
		if err := StoreLinkTickets(ctx, e.nk, tickets); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(LinkDeviceRpcRequest{SessionToken: token, LinkCode: ticket.Code})
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("panic: %v", r)
				}
			}()
			_, err = LinkDeviceRpc(ctx, NewRuntimeGoLogger(loggerForTest(t)), e.db, e.nk, string(payload))
		}()
		left, loadErr := LoadLinkTickets(ctx, e.nk)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		return err, left[ticket.Code] != nil
	}

	for name, token := range namelessTokens(t, e) {
		err, codeIsGood := link(token)
		var rerr *runtime.Error
		if !errors.As(err, &rerr) || rerr.Message != "Unable to verify session token" || !codeIsGood {
			t.Errorf("%s: error %v, link code still good: %t; want the token refused and the code untouched", name, err, codeIsGood)
		}
	}
	if slices.Contains(unlinkTestDevices(t, e.db, uuid.Nil.String()), ticket.XPID.Token()) {
		t.Error("the headset is linked to the system user")
	}

	// A player's own session links the headset, and uses the code up.
	if err, codeIsGood := link(e.webSignIn(t, player).Token); err != nil || codeIsGood {
		t.Errorf("a player's token: error %v, link code still good: %t", err, codeIsGood)
	}
	if got := unlinkTestDevices(t, e.db, player); !slices.Equal(got, []string{ticket.XPID.Token()}) {
		t.Errorf("the player's headsets = %v, want the one linked", got)
	}
}
