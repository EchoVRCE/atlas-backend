package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
)

// journalTable is a read-only stand-in for the storage table: just enough of a
// database/sql driver to answer the queries LocalStorageIndex.load issues.
// userIDs is in ascending order, as the load's ORDER BY returns it.
type journalTable struct {
	userIDs []string
	values  []string
	at      time.Time
}

func (j *journalTable) Connect(context.Context) (driver.Conn, error) { return j, nil }
func (j *journalTable) Driver() driver.Driver                        { return nil }
func (j *journalTable) Close() error                                 { return nil }
func (j *journalTable) Begin() (driver.Tx, error)                    { return nil, errors.New("read only") }
func (j *journalTable) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepared statements are not supported")
}

func (j *journalTable) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	// The probe for a row past the last one loaded: ($1 collection, $2 key, $3 user_id).
	probe := strings.HasPrefix(strings.TrimSpace(query), "SELECT 1")
	limit, after := 1, ""
	if probe {
		after = args[2].Value.(string)
	} else {
		// A page: ($1 collection, $2 limit, $3 key[, $4 user_id]).
		limit = int(args[1].Value.(int64))
		if len(args) == 4 {
			after = args[3].Value.(string)
		}
	}

	rows := &journalTableRows{columns: 8}
	if probe {
		rows.columns = 1
	}
	for i, userID := range j.userIDs {
		if userID <= after {
			continue
		}
		if len(rows.data) == limit {
			break
		}
		if probe {
			rows.data = append(rows.data, []driver.Value{int64(1)})
			continue
		}
		rows.data = append(rows.data, []driver.Value{
			userID, StorageKeyEnforcementJournal, "v1", j.values[i], int64(0), int64(0), j.at, j.at,
		})
	}
	return rows, nil
}

type journalTableRows struct {
	columns int
	data    [][]driver.Value
}

func (r *journalTableRows) Columns() []string { return make([]string, r.columns) }
func (r *journalTableRows) Close() error      { return nil }
func (r *journalTableRows) Next(dest []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(dest, r.data[0])
	r.data = r.data[1:]
	return nil
}

// TestEnforcementJournalIndex_LoadsPastTenThousand pins that a guild's journal
// list is complete after a start-up on a server with more than 10,000 journals.
//
// Every player who logs in gets a journal, almost always an empty one, and the
// load takes them in user id order. With a limit below the size of the
// collection, a suspended player whose id sorts late is missing from
// enforcement/journals until his journal is next written.
//
// The index is registered from the journal's own declaration, except that
// IndexOnly is on, so that List answers without a database.
func TestEnforcementJournalIndex_LoadsPastTenThousand(t *testing.T) {
	const journals = 12_000
	groupID := uuid.Must(uuid.NewV4()).String()

	table := &journalTable{at: time.Now().UTC()}
	for i := 1; i <= journals; i++ {
		userID := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
		journal := NewGuildEnforcementJournal(userID)
		if i == 1 || i == journals {
			journal = charSuspendedJournal(userID, groupID, "test")
		}
		table.userIDs = append(table.userIDs, userID)
		table.values = append(table.values, charJournalJSON(t, journal))
	}
	first, last := table.userIDs[0], table.userIDs[journals-1]

	db := sql.OpenDB(table)
	t.Cleanup(func() { _ = db.Close() })

	meta := (&GuildEnforcementJournal{}).StorageIndexes()[0]
	si := charNode(t, db, charIndexSpec{
		name:       meta.Name,
		collection: meta.Collection,
		key:        meta.Key,
		fields:     meta.Fields,
		maxEntries: meta.MaxEntries,
		indexOnly:  true,
	})
	if err := si.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}

	query := fmt.Sprintf("+value.guild_ids:%s", Query.EscapeIndexValue(groupID))
	objs, _, err := si.List(context.Background(), uuid.Nil, meta.Name, query, 100, nil, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := make(map[string]bool, len(objs.Objects))
	for _, obj := range objs.Objects {
		found[obj.UserId] = true
	}

	if !found[first] {
		t.Fatalf("control: the journal that sorts first is not listed")
	}
	if !found[last] {
		t.Errorf("the journal that sorts last of %d is not listed: the index was cut at %d entries", journals, meta.MaxEntries)
	}
	if len(found) != 2 {
		t.Errorf("listed %d journals for the guild, want 2", len(found))
	}
}
