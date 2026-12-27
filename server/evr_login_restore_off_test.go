package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// statementLog is every statement that a database is sent, with its arguments.
type statementLog struct {
	mu   sync.Mutex
	sent []sentStatement
	hook func(sentStatement) // called before the statement is sent
}

type sentStatement struct{ text, args string }

func (l *statementLog) add(text string, args []any) {
	data, err := json.Marshal(args)
	if err != nil {
		data = fmt.Append(nil, args...)
	}
	s := sentStatement{strings.Join(strings.Fields(text), " "), string(data)}
	l.mu.Lock()
	l.sent = append(l.sent, s)
	hook := l.hook
	l.mu.Unlock()
	if hook != nil {
		hook(s)
	}
}

func (l *statementLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	l.add(q.SQL, q.Args)
	return ctx
}
func (l *statementLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (l *statementLog) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}
func (l *statementLog) TraceBatchQuery(_ context.Context, _ *pgx.Conn, q pgx.TraceBatchQueryData) {
	l.add(q.SQL, q.Args)
}
func (l *statementLog) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// onEach has f called before each statement from now on.
func (l *statementLog) onEach(f func(sentStatement)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hook = f
}

// about is how many statements name something.
func (l *statementLog) about(name string) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.sent {
		if strings.Contains(s.text+s.args, name) {
			n++
		}
	}
	return n
}

// take empties the log once nothing more is sent, and returns how many statements there were and a digest of their texts.
func (l *statementLog) take() (int, string) {
	for before := -1; ; time.Sleep(150 * time.Millisecond) {
		l.mu.Lock()
		if len(l.sent) == before {
			break
		}
		before = len(l.sent)
		l.mu.Unlock()
	}
	defer l.mu.Unlock()
	texts := make([]string, 0, len(l.sent))
	for _, s := range l.sent {
		texts = append(texts, s.text)
	}
	l.sent = nil
	slices.Sort(texts)
	return len(texts), fmt.Sprintf("%.8x", sha256.Sum256([]byte(strings.Join(texts, "\n"))))
}

// logStatements is the same database, with a log of what it is sent.
func logStatements(t *testing.T, db *sql.DB) (*sql.DB, *statementLog) {
	t.Helper()
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	var cfg *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(c any) error { cfg = c.(*stdlib.Conn).Conn().Config(); return nil }))
	log := &statementLog{}
	cfg.Tracer = log
	logged := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = logged.Close() })
	return logged, log
}

// With the switch off, as it is until a site turns it on, a login, a request that names an unknown login and a moderator's
// disconnect send the database nothing about stored logins, and are answered as they always were. Nothing in this test is newer than the
// restore of a login: on the code from before it the same test passes, with the same number of statements and the same
// digest of them in its log.
func TestRestoreSwitchedOffIsNothing(t *testing.T) {
	withServiceSettings(t, &ServiceSettingsData{})
	rig := newRegistrationRig(t, zap.NewNop())
	db, log := logStatements(t, rig.nk.db)
	rig = startRegistrationRig(t, zap.NewNop(), db, rig.guilds, rig.host, rig.guild)
	for _, c := range restartedClients {
		t.Run(c.name, func(t *testing.T) {
			xpid := rig.linkedHeadset(t)
			rig.openSocket(t).logIn(t, xpid, c.profile) // an account's first login writes its profile
			login, matching := rig.openSocket(t), rig.openSocket(t)
			_, _ = log.take()

			loginID, answer := login.logIn(t, xpid, c.profile)
			want, err := evr.Marshal(evr.NewLoginSuccess(loginID, xpid), unrequireMessage, evr.NewDefaultGameSettings())
			require.NoError(t, err)
			require.Equal(t, want, answer)
			require.Zero(t, log.about("StoredLogins"))
			require.NotZero(t, log.about("storage"), "the log is empty")
			n, digest := log.take()
			t.Logf("STATEMENTS of a login: %d, %s", n, digest)

			matching.send(t, findRequest(loginID, xpid))
			require.Equal(t, answerFindRefused, matching.answer(t))
			login.send(t, profileRequest(loginID, xpid))
			require.Equal(t, answerProfile, login.answer(t))
			require.Zero(t, log.about("StoredLogins"))
			n, digest = log.take()
			t.Logf("STATEMENTS of the requests that name it: %d, %s", n, digest)

			unknown := uuid.Must(uuid.NewV1())
			for _, request := range []evr.Message{
				profileRequest(unknown, xpid),
				findRequest(unknown, xpid),
				&evr.GenericMessage{Session: unknown, AcctId: xpid.AccountId, MessageType: evr.ToSymbol("ovr_social_member_data")},
			} {
				socket := rig.openSocket(t)
				socket.send(t, request)
				require.Zero(t, socket.answer(t), "%T was answered", request)
			}
			socket := rig.openSocket(t)
			for range 5 {
				socket.send(t, &evr.UpdateClientProfile{LoginSessionID: unknown, XPID: xpid})
				require.NoError(t, socket.conn.SetReadDeadline(time.Now().Add(20*time.Second)))
				_, data, err := socket.conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, unrequireBytes, data)
			}
			require.Zero(t, log.about("StoredLogins"))
			n, digest = log.take()
			t.Logf("STATEMENTS of the requests that name an unknown login: %d, %s", n, digest)

			_, err = DisconnectUserID(context.Background(), rig.nk, rig.host.String(), false, true, false)
			require.NoError(t, err)
			require.Zero(t, login.answer(t), "a moderator disconnected the player")
			require.Zero(t, log.about("StoredLogins"))
			n, digest = log.take()
			t.Logf("STATEMENTS of a moderator's disconnect: %d, %s", n, digest)
		})
	}
	require.Zero(t, rig.metrics.count("login_restore"))
}

// A login that was stored while the switch was on is not looked at while it is off, and is there when it is on again.
func TestStoredLoginWhileSwitchedOff(t *testing.T) {
	on := &ServiceSettingsData{}
	require.NoError(t, json.Unmarshal([]byte(`{"restore_login_sessions": true}`), on))
	withServiceSettings(t, on)
	rig := newRegistrationRig(t, zap.NewNop())
	xpid := rig.linkedHeadset(t)
	loginID, _ := rig.openSocket(t).logIn(t, xpid, loginProfileJSON(questBuild))

	ServiceSettingsUpdate(&ServiceSettingsData{})
	db, log := logStatements(t, rig.nk.db)
	off := startRegistrationRig(t, zap.NewNop(), db, rig.guilds, rig.host, rig.guild)
	for _, request := range []evr.Message{profileRequest(loginID, xpid), findRequest(loginID, xpid)} {
		socket := off.openSocket(t)
		socket.send(t, request)
		require.Zero(t, socket.answer(t), "%T was answered", request)
	}
	require.Zero(t, log.about("StoredLogins"))
	require.Zero(t, off.metrics.count("login_restore"))

	ServiceSettingsUpdate(on)
	socket := off.openSocket(t)
	socket.send(t, profileRequest(loginID, xpid))
	require.Equal(t, answerProfile, socket.answer(t))
}
