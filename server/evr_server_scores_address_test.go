package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
)

// stubLookupDriver answers the two lookups an RPC makes by Discord id: the user
// of a Discord id and the group of a guild id. The DSN is the id it answers.
type stubLookupDriver struct{}

func (stubLookupDriver) Open(name string) (driver.Conn, error) { return stubLookupConn{id: name}, nil }

type stubLookupConn struct{ id string }

func (c stubLookupConn) Prepare(query string) (driver.Stmt, error) {
	columns := 1
	if strings.Contains(query, "disable_time") {
		columns = 2
	}
	return stubLookupStmt{id: c.id, columns: columns}, nil
}
func (stubLookupConn) Close() error              { return nil }
func (stubLookupConn) Begin() (driver.Tx, error) { return nil, driver.ErrSkip }

type stubLookupStmt struct {
	id      string
	columns int
}

func (stubLookupStmt) Close() error                               { return nil }
func (stubLookupStmt) NumInput() int                              { return -1 }
func (stubLookupStmt) Exec([]driver.Value) (driver.Result, error) { return nil, driver.ErrSkip }
func (s stubLookupStmt) Query([]driver.Value) (driver.Rows, error) {
	return &stubLookupRows{stubLookupStmt: s}, nil
}

type stubLookupRows struct {
	stubLookupStmt
	done bool
}

func (r *stubLookupRows) Columns() []string { return []string{"id", "disable_time"}[:r.columns] }
func (r *stubLookupRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.id
	return nil
}

var registerStubLookupDriver sync.Once

func openStubLookupDB(t *testing.T, id string) *sql.DB {
	t.Helper()
	registerStubLookupDriver.Do(func() { sql.Register("stub-lookup", stubLookupDriver{}) })
	db, err := sql.Open("stub-lookup", id)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// The scores of the servers a player has pinged: the same scores for everybody,
// the servers' addresses for Global Private Data Access only.
func TestServerScoresRPC_AddressesOnlyWithPrivateDataAccess(t *testing.T) {
	servers := map[string]int{"203.0.113.10": 20, "203.0.113.11": 60, "198.51.100.12": 90}
	history := NewLatencyHistory()
	for ip, rtt := range servers {
		history.Add(net.ParseIP(ip), rtt, 10, time.Now().Add(-time.Hour))
	}
	stored, err := json.Marshal(history)
	require.NoError(t, err)
	player := uuid.Must(uuid.NewV4()).String()
	nk := newOCCTestNakamaModule()
	nk.seedObject(player, LatencyHistoryStorageCollection, LatencyHistoryStorageKey, string(stored))
	db := openStubLookupDB(t, player)

	ask := func(caller string, perms *UserPermissions) (string, map[string]float64) {
		t.Helper()
		ctx := WithUserPermissions(context.Background(), perms)
		if caller != "" {
			ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_USER_ID, caller) //nolint:staticcheck // nakama runtime ctx keys are plain strings
		}
		out, err := ServerScoresRPC(ctx, nil, db, nk, `{"discord_ids":["1","2","3","4","5","6","7","8"],"min_rtt":10,"max_rtt":200,"threshold_rtt":150}`)
		require.NoError(t, err)
		response := ServerScoresRPCResponse{}
		require.NoError(t, json.Unmarshal([]byte(out), &response))
		return out, response.Scores
	}

	caller := uuid.Must(uuid.NewV4()).String()
	_, withAccess := ask(caller, &UserPermissions{IsGlobalPrivateDataAccess: true})
	require.ElementsMatch(t, slices.Collect(maps.Keys(servers)), slices.Collect(maps.Keys(withAccess)))

	for name, perms := range map[string]*UserPermissions{"player": {}, "operator without the access": {IsGlobalOperator: true}} {
		out, scores := ask(caller, perms)
		for ip := range servers {
			require.NotContains(t, out, ip, name)
			// The plain hash of an address is as good as the address.
			require.NotContains(t, out, EncodeEndpointID(ip), name)
		}
		require.ElementsMatch(t, slices.Collect(maps.Values(withAccess)), slices.Collect(maps.Values(scores)), "%s: the same scores", name)
		_, again := ask(caller, perms)
		require.Equal(t, scores, again, "%s: a server keeps its key from one answer to the next", name)
	}
	out, scores := ask("", &UserPermissions{IsGlobalPrivateDataAccess: true})
	require.Len(t, scores, len(servers))
	for ip := range servers {
		require.NotContains(t, out, ip, "no caller")
	}
}

// One server has one id for each purpose, and keeps it.
func TestSaltedEndpointID_OneForEachPurpose(t *testing.T) {
	const ip = "203.0.113.10"
	scores, other := SaltedEndpointID(serverScoresPurpose, ip), SaltedEndpointID("another", ip)
	require.NotEqual(t, scores, other)
	require.Equal(t, scores, SaltedEndpointID(serverScoresPurpose, ip))
	require.Equal(t, other, SaltedEndpointID("another", ip))
	require.NotEqual(t, scores, SaltedEndpointID(serverScoresPurpose, "203.0.113.11"))
}
