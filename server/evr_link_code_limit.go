package server

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// A link code is four characters and stays good until it is used or the server restarts, so whoever may try codes
// without end finds one in time, and the headset that showed it is then his. These are the wrong codes
// link/usernamedevice takes before it stops answering: enough for a player who mistypes, few enough that trying
// codes leads nowhere.
const (
	// linkCodeMissesPerAccount is per account and hour: ten at once, then one every six minutes.
	linkCodeMissesPerAccount = 10
	// linkCodeMissesPerAddress is per address and hour, over all accounts: ten players behind one address may
	// mistype, a stack of accounts there gains nothing.
	linkCodeMissesPerAddress = 20
	linkCodeMissesPer        = time.Hour
)

// linkCodeMisses is the process's own count for link/usernamedevice.
var linkCodeMisses = newLinkCodeLimiter()

// linkCodeLimiter counts the wrong link codes of an account and of an address, with the buckets of device/auth/poll.
// Past either limit nothing is answered, a right code included, and no ticket is read.
type linkCodeLimiter struct {
	// mu is held from the look at the limit to the count of the miss: calls sent all at once are then tried one
	// after the other, and none of them gets past a limit the ones before it have reached.
	mu                   sync.Mutex
	byAccount, byAddress *deviceAuthRateLimiter
}

func newLinkCodeLimiter() *linkCodeLimiter {
	return &linkCodeLimiter{
		byAccount: newDeviceAuthRateLimiter(linkCodeMissesPerAccount, linkCodeMissesPer),
		byAddress: newDeviceAuthRateLimiter(linkCodeMissesPerAddress, linkCodeMissesPer),
	}
}

// exchange is ExchangeLinkCode for the caller userID at clientIP, under the limits. A code nobody was given counts; a
// right one does not, and neither does a failure of ours.
func (l *linkCodeLimiter) exchange(ctx context.Context, nk runtime.NakamaModule, logger runtime.Logger, userID, clientIP, linkCode string, now time.Time) (*LinkTicket, error) {
	address := linkCodeAddressKey(clientIP)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.byAccount.spent(userID, now) || l.byAddress.spent(address, now) {
		logger.WithField("user_id", userID).Warn("link/usernamedevice: too many wrong link codes from this account or its address")
		return nil, runtime.NewError("too many attempts, try again later", StatusResourceExhausted)
	}

	ticket, err := ExchangeLinkCode(ctx, nk, logger, linkCode)
	var rerr *runtime.Error
	if errors.As(err, &rerr) && rerr.Code == StatusNotFound {
		l.byAccount.allow(userID, now)
		l.byAddress.allow(address, now)
	}
	return ticket, err
}

// linkCodeAddressKey is what an address is counted under: an IPv6 caller is his /64, which is his to pick addresses
// from. Callers without an address, which the HTTP side never makes, are counted together.
func linkCodeAddressKey(clientIP string) string {
	addr, err := netip.ParseAddr(clientIP)
	if err != nil {
		return clientIP
	}
	if addr = addr.Unmap(); addr.Is6() {
		if prefix, err := addr.WithZone("").Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}
