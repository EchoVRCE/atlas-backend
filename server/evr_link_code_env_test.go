package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// link/usernamedevice: the website's code page links the headset whose game shows a code to the signed-in player's own
// account.

type linkCodeEnv struct {
	*sessionVarsEnv
	t *testing.T
	// vars is what the caller's token carries beside his id, nil for nothing.
	vars map[string]string
}

func newLinkCodeEnv(t *testing.T) *linkCodeEnv {
	e := newSessionVarsEnv(t)
	e.nk.metrics, e.nk.storageIndex = metrics, storageIdx
	return &linkCodeEnv{sessionVarsEnv: e, t: t}
}

var linkTestAddresses atomic.Uint32

// address is one no other test uses: the limits are the process's own.
func (e *linkCodeEnv) address() string {
	n := linkTestAddresses.Add(1)
	return fmt.Sprintf("198.18.%d.%d", n/250, 1+n%250)
}

// ticket is the code a new headset's game shows; gameIP is where that game asked for it.
func (e *linkCodeEnv) ticket(gameIP string) *LinkTicket {
	e.t.Helper()
	xpid, err := evr.ParseEvrId(fmt.Sprintf("OVR-ORG-%d", 1_000_000_000_000+rand.Int64N(1_000_000_000_000)))
	if err != nil {
		e.t.Fatal(err)
	}
	tickets, err := LoadLinkTickets(context.Background(), e.nk)
	if err != nil {
		e.t.Fatal(err)
	}
	ticket := generateLinkTicket(tickets, *xpid, gameIP, &evr.LoginProfile{})
	if err := StoreLinkTickets(context.Background(), e.nk, tickets); err != nil {
		e.t.Fatal(err)
	}
	return ticket
}

func (e *linkCodeEnv) isGood(code string) bool {
	e.t.Helper()
	tickets, err := LoadLinkTickets(context.Background(), e.nk)
	if err != nil {
		e.t.Fatal(err)
	}
	return tickets[code] != nil
}

// callAs is the page's request to fn; callerID "" is a call without a session. It returns the error's code, 0 for none.
func (e *linkCodeEnv) callAs(fn rpcFunction, callerID, ip, userID, code string) (string, int) {
	e.t.Helper()
	ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_CLIENT_IP, ip) //nolint:staticcheck // runtime context keys are strings
	if callerID != "" {
		ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_USER_ID, callerID) //nolint:staticcheck
	}
	if e.vars != nil {
		ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_VARS, e.vars) //nolint:staticcheck
	}
	payload, _ := json.Marshal(LinkUserIdDeviceRpcRequest{UserID: userID, LinkCode: code})
	out, err := fn(ctx, NewRuntimeGoLogger(loggerForTest(e.t)), e.db, e.nk, string(payload))
	if err == nil {
		return out, 0
	}
	var rerr *runtime.Error
	if !errors.As(err, &rerr) {
		e.t.Fatalf("not a runtime error, so the caller would see an internal error: %v", err)
	}
	return out, rerr.Code
}

// link is a signed-in player's own request to the handler itself.
func (e *linkCodeEnv) link(player, ip, code string) int {
	e.t.Helper()
	_, status := e.callAs(LinkUserIdDeviceRpc, player, ip, player, code)
	return status
}

// unknownLinkCode is a code of the right form that no game shows: B is not one of a code's letters.
const unknownLinkCode = "BBBB"
