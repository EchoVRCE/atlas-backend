package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// altUnlinkNK keeps login histories in memory and offers every one of them as a
// candidate alternate, as the index would for accounts sharing an address.
type altUnlinkNK struct {
	runtime.NakamaModule
	histories map[string]string
}

func (n *altUnlinkNK) StorageRead(_ context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	var out []*api.StorageObject
	for _, r := range reads {
		if v, ok := n.histories[r.UserID]; ok {
			out = append(out, &api.StorageObject{Collection: r.Collection, Key: r.Key, UserId: r.UserID, Value: v, Version: "v"})
		}
	}
	return out, nil
}

func (n *altUnlinkNK) StorageWrite(_ context.Context, writes []*runtime.StorageWrite) ([]*api.StorageObjectAck, error) {
	acks := make([]*api.StorageObjectAck, 0, len(writes))
	for _, w := range writes {
		n.histories[w.UserID] = w.Value
		acks = append(acks, &api.StorageObjectAck{UserId: w.UserID, Version: "v"})
	}
	return acks, nil
}

func (n *altUnlinkNK) StorageIndexList(context.Context, string, string, string, int, []string, string) (*api.StorageObjects, string, error) {
	objs := &api.StorageObjects{}
	for id := range n.histories {
		objs.Objects = append(objs.Objects, &api.StorageObject{UserId: id})
	}
	return objs, "", nil
}

func (n *altUnlinkNK) AccountsGetId(context.Context, []string) ([]*api.Account, error) {
	return nil, nil
}

func (n *altUnlinkNK) load(t *testing.T, userID string) *LoginHistory {
	t.Helper()
	h := NewLoginHistory(userID)
	if err := StorableRead(context.Background(), n, userID, h, false); err != nil {
		t.Fatal(err)
	}
	return h
}

func (n *altUnlinkNK) login(t *testing.T, userID string) {
	t.Helper()
	h := n.load(t, userID)
	if _, err := h.UpdateAlternates(context.Background(), NewRuntimeGoLogger(loggerForTest(t)), n); err != nil {
		t.Fatal(err)
	}
	if err := StorableWrite(context.Background(), n, userID, h); err != nil {
		t.Fatal(err)
	}
}

func TestBreakAlternatesRPC_StaysBrokenUntilUndone(t *testing.T) {
	id := func() string { return uuid.Must(uuid.NewV4()).String() }
	a, b, c := id(), id(), id()
	nk := &altUnlinkNK{histories: map[string]string{}}
	for i, user := range []string{a, b, c} {
		h := NewLoginHistory(user)
		h.History = map[string]*LoginHistoryEntry{"entry": {
			XPID: evr.EvrId{PlatformCode: evr.OVR_ORG, AccountId: uint64(1000 + i)}, ClientIP: "203.0.113.7",
			CreatedAt: time.Now(), UpdatedAt: time.Now(), LoginData: &evr.LoginProfile{},
		}}
		data, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		nk.histories[user] = string(data)
	}
	everyoneLogsIn := func() {
		for range 2 {
			for _, user := range []string{a, b, c} {
				nk.login(t, user)
			}
		}
	}
	call := func(undo bool) {
		t.Helper()
		ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, id()) //nolint:staticcheck // runtime context keys are strings
		if _, err := BreakAlternatesRPC(ctx, NewRuntimeGoLogger(loggerForTest(t)), nil, nk, fmt.Sprintf(`{"user_id_1":%q,"user_id_2":%q,"undo":%t}`, a, b, undo)); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(when, user string, want ...string) {
		t.Helper()
		first, second := nk.load(t, user).AlternateIDs()
		slices.Sort(want)
		if !slices.Equal(first, want) || len(second) != 0 {
			t.Errorf("%s: alternates of %s = %v, second degree %v; want %v and none", when, user, first, second, want)
		}
	}

	everyoneLogsIn()
	expect("before", a, b, c)
	expect("before", b, a, c)

	call(false)
	expect("unlinked", a, c)
	expect("unlinked", b, c)

	// They still share an address, and both are still linked to c.
	everyoneLogsIn()
	expect("after logins", a, c)
	expect("after logins", b, c)
	expect("after logins", c, a, b)

	call(true)
	everyoneLogsIn()
	expect("undone", a, b, c)
	expect("undone", b, a, c)
}
