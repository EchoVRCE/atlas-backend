package server

import (
	"fmt"
	"strings"

	"github.com/blugelabs/bluge"
	"github.com/heroiclabs/nakama-common/runtime"
)

// privateMatchFields are the fields of the match index (MapMatchIndexEntry) that
// tell a game server's or a player's network address, their place on the map, or
// a login's id. The index is built from the whole label, so a search on one of
// these answers what the label shown to the caller leaves out.
// TestMatchFields_EveryFieldIsClassified fails when the label gains a field that
// is neither here nor in the test's list of open ones.
var privateMatchFields = []string{
	"label_string", // the whole label, as text
	"label.broadcaster.sid",
	"label.broadcaster.endpoint",
	"label.broadcaster.endpoint_id",
	"label.broadcaster.geohash",
	"label.broadcaster.latitude",
	"label.broadcaster.longitude",
	"label.broadcaster.asn",
	"label.players.client_ip",
	"label.players.session_id",
	"label.players.geohash",
}

// checkMatchQuery refuses a match query that searches on one of
// privateMatchFields. It is for callers without GroupGlobalPrivateDataAccess. A
// query that does not parse is left to the search itself, which has the same
// parser and answers with the error.
func checkMatchQuery(query string) error {
	parsed, err := ParseQueryString(query)
	if err != nil {
		return nil
	}
	if field, found := findPrivateMatchField(parsed); found {
		return errPrivateMatchField(field)
	}
	return nil
}

func errPrivateMatchField(field string) error {
	return runtime.NewError(fmt.Sprintf("matches cannot be searched by %q without Global Private Data Access", field), StatusPermissionDenied)
}

// findPrivateMatchField returns the first private field that the query searches
// on. It reads the parsed query, so the way the field was written does not matter.
func findPrivateMatchField(query bluge.Query) (string, bool) {
	switch q := query.(type) {
	case *bluge.BooleanQuery:
		for _, clauses := range [][]bluge.Query{q.Musts(), q.Shoulds(), q.MustNots()} {
			for _, clause := range clauses {
				if field, found := findPrivateMatchField(clause); found {
					return field, true
				}
			}
		}
		return "", false
	case *bluge.MatchAllQuery, *bluge.MatchNoneQuery:
		return "", false
	case interface{ Field() string }:
		for _, private := range privateMatchFields {
			if q.Field() == private || strings.HasPrefix(q.Field(), private+".") {
				return q.Field(), true
			}
		}
		return "", false
	default:
		// The parser makes no other kind of query. One that it learns to make is refused until it is read here.
		return fmt.Sprintf("%T", query), true
	}
}
