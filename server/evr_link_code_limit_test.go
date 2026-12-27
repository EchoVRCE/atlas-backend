package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// An account's wrong codes are limited wherever they come from; past the limit a right code is not looked at either,
// and stays good for the player it belongs to.
func TestLinkCodeLimit_PerAccount(t *testing.T) {
	e := newLinkCodeEnv(t)
	guesser, player := portalTestUser(t, e.db), portalTestUser(t, e.db)
	ticket := e.ticket("203.0.113.7")

	for i := range linkCodeMissesPerAccount {
		if code := e.link(guesser, e.address(), unknownLinkCode); code != StatusNotFound {
			t.Fatalf("wrong code %d: code %d, want not found", i+1, code)
		}
	}
	for name, linkCode := range map[string]string{"a wrong code": unknownLinkCode, "a right code": ticket.Code} {
		if code := e.link(guesser, e.address(), linkCode); code != StatusResourceExhausted {
			t.Errorf("%s past the limit: code %d, want too many attempts", name, code)
		}
	}
	if !e.isGood(ticket.Code) || len(unlinkTestDevices(t, e.db, guesser)) != 0 {
		t.Error("a call past the limit used the code up or linked the headset")
	}
	if code := e.link(player, e.address(), ticket.Code); code != 0 {
		t.Errorf("another player, with the code of his own headset: code %d", code)
	}
}

// An address's wrong codes are limited over all its accounts; an account that made none is served from elsewhere.
func TestLinkCodeLimit_PerAddress(t *testing.T) {
	e := newLinkCodeEnv(t)
	address := e.address()
	for left := linkCodeMissesPerAddress; left > 0; {
		account := portalTestUser(t, e.db)
		for range min(left, linkCodeMissesPerAccount-1) {
			if code := e.link(account, address, unknownLinkCode); code != StatusNotFound {
				t.Fatalf("a wrong code within the limits: code %d, want not found", code)
			}
			left--
		}
	}
	player := portalTestUser(t, e.db)
	ticket := e.ticket("203.0.113.7")
	if code := e.link(player, address, ticket.Code); code != StatusResourceExhausted {
		t.Errorf("a new account at the address: code %d, want too many attempts", code)
	}
	if code := e.link(player, e.address(), ticket.Code); code != 0 {
		t.Errorf("the same account from another address: code %d", code)
	}
}

// The limit wears off: one try after a while, all of them after an hour.
func TestLinkCodeLimit_Expires(t *testing.T) {
	e := newLinkCodeEnv(t)
	limits, start := newLinkCodeLimiter(), time.Now()
	try := func(after time.Duration, code string) int {
		return e.exchange(limits, "account", "192.0.2.1", code, start.Add(after))
	}
	misses := func(after time.Duration) (n int) {
		for try(after, unknownLinkCode) == StatusNotFound {
			n++
		}
		return n
	}

	if n := misses(0); n != linkCodeMissesPerAccount {
		t.Fatalf("%d wrong codes at once, want %d", n, linkCodeMissesPerAccount)
	}
	ticket := e.ticket("203.0.113.7")
	one := linkCodeMissesPer / linkCodeMissesPerAccount
	if code := try(one-time.Second, ticket.Code); code != StatusResourceExhausted {
		t.Errorf("just before a try is back: code %d, want too many attempts", code)
	}
	if code := try(one+time.Second, ticket.Code); code != 0 {
		t.Errorf("the right code once a try is back: code %d", code)
	}
	if n := misses(one + time.Second); n != 1 {
		t.Errorf("%d wrong codes once a try is back, want 1", n)
	}
	if n := misses(one + time.Second + linkCodeMissesPer); n != linkCodeMissesPerAccount {
		t.Errorf("%d wrong codes an hour later, want %d", n, linkCodeMissesPerAccount)
	}
}

// Right codes and failures of the server's own are not counted.
func TestLinkCodeLimit_OnlyWrongCodesCount(t *testing.T) {
	e := newLinkCodeEnv(t)
	limits, now := newLinkCodeLimiter(), time.Now()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for range 2 * linkCodeMissesPerAddress {
		if _, err := limits.exchange(gone, e.nk, NewRuntimeGoLogger(loggerForTest(t)), "account", "192.0.2.1", unknownLinkCode, now); err == nil {
			t.Fatal("the storage was read with a context that is over")
		}
		if code := e.exchange(limits, "account", "192.0.2.1", e.ticket("203.0.113.7").Code, now); code != 0 {
			t.Fatalf("a right code: code %d", code)
		}
	}
}

// Calls sent all at once get no more tries than calls sent one after the other.
func TestLinkCodeLimit_CallsAtOnce(t *testing.T) {
	e := newLinkCodeEnv(t)
	limits, now := newLinkCodeLimiter(), time.Now()
	var tried, refused, other atomic.Int32
	var wg sync.WaitGroup
	for range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch e.exchange(limits, "account", "192.0.2.1", unknownLinkCode, now) {
			case StatusNotFound:
				tried.Add(1)
			case StatusResourceExhausted:
				refused.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	if tried.Load() != linkCodeMissesPerAccount || other.Load() != 0 {
		t.Errorf("%d tried, %d refused, %d otherwise; want %d tried and the rest refused", tried.Load(), refused.Load(), other.Load(), linkCodeMissesPerAccount)
	}
}

// exchange is one try at these limits; it returns the error's code, 0 for none, -1 for an error without one.
func (e *linkCodeEnv) exchange(limits *linkCodeLimiter, account, ip, code string, now time.Time) int {
	_, err := limits.exchange(context.Background(), e.nk, NewRuntimeGoLogger(loggerForTest(e.t)), account, ip, code, now)
	var rerr *runtime.Error
	switch {
	case err == nil:
		return 0
	case errors.As(err, &rerr):
		return rerr.Code
	}
	return -1
}

func TestLinkCodeAddressKey(t *testing.T) {
	for _, c := range []struct{ ip, want string }{
		{"192.0.2.1", "192.0.2.1"},
		{"::ffff:192.0.2.1", "192.0.2.1"},
		{"2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"2001:db8:1:2:ffff::9", "2001:db8:1:2::/64"},
		{"2001:db8:1:3::1", "2001:db8:1:3::/64"},
		{"fe80::1%en0", "fe80::/64"},
		{"", ""},
	} {
		if got := linkCodeAddressKey(c.ip); got != c.want {
			t.Errorf("%q is counted under %q, want %q", c.ip, got, c.want)
		}
	}
}
