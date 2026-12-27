package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
)

// The poll of a device code is bound to the address that asked for the code: the
// four characters alone must not be enough to fetch the approver's session.

// unknownCodeAnswer is, byte for byte, what device/auth/poll answers for a code
// that does not exist.
const unknownCodeAnswer = `{"status":"expired"}`

var deviceAuthTestAddress atomic.Uint32

// addressCtx puts a caller's address into ctx, as the node does for an RPC.
func addressCtx(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, runtime.RUNTIME_CTX_CLIENT_IP, ip) //nolint:staticcheck // runtime context keys are strings
}

// newCallerCtx is a call without a session from an address no other test uses:
// the limiters of the misses are the process's own.
func newCallerCtx() context.Context {
	return addressCtx(context.Background(), fmt.Sprintf("2001:db8::%x", deviceAuthTestAddress.Add(1)))
}

type deviceAuthFlow struct {
	t      *testing.T
	nk     *fakeDeviceAuthNK
	logger runtime.Logger
}

func newDeviceAuthFlow(t *testing.T) *deviceAuthFlow {
	return &deviceAuthFlow{t: t, nk: &fakeDeviceAuthNK{}, logger: newFakeDeviceAuthLogger(t)}
}

// ask is the launcher's device/auth/request; it returns the code.
func (f *deviceAuthFlow) ask(ctx context.Context) string {
	f.t.Helper()
	out, err := DeviceAuthRequestRpc(ctx, f.logger, nil, f.nk, "")
	require.NoError(f.t, err)
	var answer struct {
		Code string `json:"code"`
	}
	require.NoError(f.t, json.Unmarshal([]byte(out), &answer))
	return answer.Code
}

// approve is device/auth/verify by user-1 in a browser, at an address of its own.
func (f *deviceAuthFlow) approve(code string) {
	f.t.Helper()
	ctx := addressCtx(sessionCtx("user-1", "alice", nil), "192.0.2.200")
	_, err := deviceAuthVerify(ctx, f.logger, f.nk, fakeDiscordLookup, newDeviceAuthRateLimiter(10, time.Minute), codePayload(code))
	require.NoError(f.t, err)
}

func (f *deviceAuthFlow) poll(ctx context.Context, code string) (string, error) {
	return DeviceAuthPollRpc(ctx, f.logger, nil, f.nk, codePayload(code))
}

// unknown is a code nobody asked for.
func (f *deviceAuthFlow) unknown() string {
	pending := f.nk.pending(f.t)
	for {
		code := generateDeviceAuthCode()
		if _, exists := pending[code]; !exists {
			return code
		}
	}
}

// The asker hears "pending", then gets the approver's session, once.
func TestDeviceAuthPollGivesTheAskerTheSessionOnce(t *testing.T) {
	f := newDeviceAuthFlow(t)
	asker := newCallerCtx()
	code := f.ask(asker)

	out, err := f.poll(asker, code)
	require.NoError(t, err)
	require.Equal(t, `{"status":"pending"}`, out)

	f.approve(code)
	out, err = f.poll(asker, code)
	require.NoError(t, err)
	require.Contains(t, out, `"status":"verified"`)
	require.Contains(t, out, "tok-user-1")
	require.Empty(t, f.nk.pending(t))

	out, err = f.poll(asker, code)
	require.NoError(t, err)
	require.Equal(t, unknownCodeAnswer, out)
}

// Another address gets the answer of an unknown code, before and after the
// approval, and changes nothing: the asker still gets the session.
func TestDeviceAuthPollFromAnotherAddressIsAnUnknownCode(t *testing.T) {
	f := newDeviceAuthFlow(t)
	asker, other := newCallerCtx(), newCallerCtx()
	code := f.ask(asker)

	stored := f.nk.value
	out, err := f.poll(other, code)
	require.NoError(t, err)
	require.Equal(t, unknownCodeAnswer, out)
	require.Equal(t, stored, f.nk.value)

	f.approve(code)
	stored = f.nk.value
	out, err = f.poll(other, code)
	require.NoError(t, err)
	require.Equal(t, unknownCodeAnswer, out)
	require.Equal(t, stored, f.nk.value)

	out, err = f.poll(asker, code)
	require.NoError(t, err)
	require.Contains(t, out, "tok-user-1")
}

// A code nobody could be held to must not exist.
func TestDeviceAuthRequestWithoutAnAddressIsRefused(t *testing.T) {
	f := newDeviceAuthFlow(t)
	for _, ctx := range []context.Context{context.Background(), addressCtx(context.Background(), "")} {
		out, err := DeviceAuthRequestRpc(ctx, f.logger, nil, f.nk, "")
		require.Error(t, err)
		require.Empty(t, out)
		require.Equal(t, StatusInternalError, runtimeErrCode(t, err))
	}
	require.False(t, f.nk.has, "nothing may be stored")
}

// A code stored by the build before this rule has no address: it is handed to
// nobody, approved or not, a caller without an address included.
func TestDeviceAuthPollNeverHandsOutACodeWithoutAnAddress(t *testing.T) {
	f := newDeviceAuthFlow(t)
	approved, pending := f.unknown(), f.unknown()
	require.NotEqual(t, approved, pending)
	now := time.Now().UTC()
	from, to := now.Format(time.RFC3339Nano), now.Add(DeviceAuthCodeExpiry).Format(time.RFC3339Nano)
	f.nk.has, f.nk.value = true, fmt.Sprintf(`{"%s":{"code":"%s","status":"verified","token":"tok-user-1","refresh_token":"tok-user-1","created_at":"%s","expires_at":"%s","user_id":"user-1","username":"alice","token_expiry":%d,"refresh_token_expiry":%d},`+
		`"%s":{"code":"%s","status":"pending","token":"","refresh_token":"","created_at":"%s","expires_at":"%s"}}`,
		approved, approved, from, to, now.Add(time.Hour).Unix(), now.Add(time.Hour).Unix(), pending, pending, from, to)
	require.Len(t, f.nk.pending(t), 2)

	stored := f.nk.value
	for name, ctx := range map[string]context.Context{"an address": newCallerCtx(), "no address": context.Background()} {
		for _, code := range []string{approved, pending} {
			out, err := f.poll(ctx, code)
			require.NoError(t, err, name)
			require.Equal(t, unknownCodeAnswer, out, name)
		}
	}
	require.Equal(t, stored, f.nk.value)
}

// Ten misses a minute are answered. After them the address gets no answer, not
// even for a code of its own, so that nobody can guess on from there; polling its
// own code costs nothing, and another address is not touched.
func TestDeviceAuthPollMissLimitPerAddress(t *testing.T) {
	f := newDeviceAuthFlow(t)
	guesser, neighbour := newCallerCtx(), newCallerCtx()
	own, foreign := f.ask(guesser), f.ask(neighbour)

	for i := 0; i < 50; i++ {
		out, err := f.poll(guesser, own)
		require.NoError(t, err, "poll %d of its own code", i+1)
		require.Equal(t, `{"status":"pending"}`, out)
	}
	for i := 0; i < 10; i++ {
		code := foreign
		if i%2 == 1 {
			code = f.unknown()
		}
		out, err := f.poll(guesser, code)
		require.NoError(t, err, "miss %d", i+1)
		require.Equal(t, unknownCodeAnswer, out, "miss %d", i+1)
	}
	for _, code := range []string{foreign, f.unknown(), own} {
		_, err := f.poll(guesser, code)
		require.Error(t, err)
		require.Equal(t, StatusResourceExhausted, runtimeErrCode(t, err))
	}

	out, err := f.poll(neighbour, foreign)
	require.NoError(t, err)
	require.Equal(t, `{"status":"pending"}`, out)
}

// Strangers at many addresses cannot burn a code, nor learn that it exists: the
// answers are those for a code nobody asked for, and the asker still gets the
// session after them.
func TestDeviceAuthPollStrangersDoNotBurnTheCode(t *testing.T) {
	f := newDeviceAuthFlow(t)
	asker := newCallerCtx()
	code := f.ask(asker)
	f.approve(code)
	stored := f.nk.value

	strangers := func(code string) []string {
		answers := make([]string, 0, 30)
		for i := 0; i < 30; i++ {
			out, err := f.poll(newCallerCtx(), code)
			if err != nil {
				require.Equal(t, StatusResourceExhausted, runtimeErrCode(t, err))
				out = "too many"
			}
			answers = append(answers, out)
		}
		return answers
	}
	answers := strangers(code)
	require.Equal(t, strangers(f.unknown()), answers)
	require.Equal(t, unknownCodeAnswer, answers[0])
	require.Equal(t, "too many", answers[29])
	require.Equal(t, stored, f.nk.value)

	out, err := f.poll(asker, code)
	require.NoError(t, err)
	require.Contains(t, out, "tok-user-1")
}
