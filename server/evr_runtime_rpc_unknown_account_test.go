package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// unknownAccountDB is a database that finds no row for any query, or, with err set, fails every one.
type unknownAccountDB struct{ err error }

func (d unknownAccountDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d unknownAccountDB) Driver() driver.Driver                        { return nil }
func (d unknownAccountDB) Prepare(string) (driver.Stmt, error)          { return d, d.err }
func (d unknownAccountDB) Close() error                                 { return nil }
func (d unknownAccountDB) Begin() (driver.Tx, error)                    { return nil, errors.New("read only") }
func (d unknownAccountDB) NumInput() int                                { return -1 }
func (d unknownAccountDB) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("read only")
}
func (d unknownAccountDB) Query([]driver.Value) (driver.Rows, error) { return d, nil }
func (d unknownAccountDB) Columns() []string                         { return []string{"id", "disable_time"} }
func (d unknownAccountDB) Next([]driver.Value) error                 { return io.EOF }

func openUnknownAccountDB(t *testing.T, err error) *sql.DB {
	db := sql.OpenDB(unknownAccountDB{err: err})
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// unknownAccountNK knows no account, and keeps what is written to storage.
type unknownAccountNK struct{ *muteNK }

func (unknownAccountNK) AccountGetId(context.Context, string) (*api.Account, error) {
	return nil, ErrAccountNotFound
}

const unknownDiscordID = "100000000000000009"

// A lookup that finds nobody is a 404; only a failure of ours is anything else.
func TestAccountLookupRPC_UnknownAccountIsNotFound(t *testing.T) {
	lookup := func(dbErr error, payload string) error {
		db := openUnknownAccountDB(t, dbErr)
		ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, newUserID()) //nolint:staticcheck // runtime context keys are strings
		_, err := NewRPCHandler(ctx, db, nil).AccountLookupRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), db, unknownAccountNK{newMuteNK()}, payload)
		return err
	}
	for name, payload := range map[string]string{
		"discord_id": `{"discord_id":"` + unknownDiscordID + `"}`,
		"xp_id":      `{"xp_id":"OVR-ORG-1234"}`,
		"user_id":    `{"user_id":"` + newUserID() + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			code, msg := rpcCode(t, lookup(nil, payload))
			require.Equal(t, StatusNotFound, code)
			require.Equal(t, "account not found", msg)
		})
	}

	err := lookup(errors.New("database is down"), `{"discord_id":"`+unknownDiscordID+`"}`)
	require.ErrorContains(t, err, "database is down")
	var rerr *runtime.Error
	require.False(t, errors.As(err, &rerr), "a failure must not read as an unknown account")
}

// A next match for a Discord ID without an account is refused and stored for nobody.
func TestSetNextMatchRPC_UnknownDiscordID(t *testing.T) {
	for name, tc := range map[string]struct {
		operator bool
		dbErr    error
		code     int
	}{
		"operator":                     {true, nil, StatusNotFound},
		"anyone else learns nothing":   {false, nil, StatusPermissionDenied},
		"the database does not answer": {true, errors.New("database is down"), StatusInternalError},
	} {
		t.Run(name, func(t *testing.T) {
			nk := unknownAccountNK{newMuteNK()}
			ctx := context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, newUserID()) //nolint:staticcheck // runtime context keys are strings
			ctx = WithUserPermissions(ctx, &UserPermissions{IsGlobalOperator: tc.operator})
			_, err := SetNextMatchRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), openUnknownAccountDB(t, tc.dbErr), nk, `{"discord_id":"`+unknownDiscordID+`"}`)
			code, msg := rpcCode(t, err)
			require.Equal(t, tc.code, code)
			require.False(t, strings.Contains(msg, "database is down"))
			require.Empty(t, nk.storage)
		})
	}
}
