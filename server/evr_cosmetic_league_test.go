package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func leagueID(n int) string { return fmt.Sprintf("2000000000000000%02d", n) }

// leagueForTest: seasons 1 and 2, teams A, B and C.
func leagueForTest() ([]leagueSeason, []leagueRecords) {
	const (
		hist  = "history_id,history_created_at,history_operation,record_id,created_at,team_id,player_id,vw_team\n"
		today = "record_id,created_at,team_id,player_id,vw_team\n"
		match = "record_id,created_at,match_timestamp,match_date,team_a_id,team_b_id,outcome,match_status\n"
	)
	h := func(at, op, rec, from, team string, n int) string {
		return fmt.Sprintf("x,%sT00:00:00.5+00:00,%s,%s,%sT00:00:00.123456+00:00,%s,%s,Team %s\n", at, op, rec, from, team, leagueID(n), team)
	}
	old := leagueRecords{
		"TeamPlayerHistory": []byte(hist +
			h("2024-06-01", "CREATE", "r1", "2024-06-01", "A", 1) +
			h("2024-06-01", "CREATE", "r2", "2024-06-01", "B", 2) +
			h("2024-06-01", "CREATE", "r3", "2024-06-01", "A", 3) + h("2024-06-05", "DELETE", "r3", "2024-06-01", "A", 3) + // left before the match
			h("2024-06-20", "CREATE", "r4", "2024-06-20", "A", 4) + // came after it
			h("2024-06-01", "CREATE", "r5", "2024-06-01", "C", 5) + // their team only had a forfeit
			h("2024-06-01", "CREATE", "r6", "2024-06-01", "B", 6)), // no end on record
		"TeamPlayer": []byte(today + "r1,2024-06-01T00:00:00+00:00,A," + leagueID(1) + ",Team A\n"),
		"Match": []byte(match +
			"m1,2024-06-10T00:00:00+00:00,2024-06-12T01:00:00+00:00,06/11/2024,A,B,Win,Completed\n" +
			"m2,2024-06-10T00:00:00+00:00,2024-06-12T01:00:00+00:00,06/11/2024,A,C,Win,Forfeited\n" +
			"m3,2024-06-10T00:00:00+00:00,2024-06-13T01:00:00+00:00,06/12/2024,C,B,,Pending\n"),
	}
	live := leagueRecords{
		"TeamPlayerHistory": []byte(hist +
			h("2024-10-02", "DELETE", "r2", "2024-06-01", "B", 2) + h("2024-10-03", "INSERT", "r2", "2024-06-01", "B", 2) + // the team was put back
			h("2024-11-20", "DELETE", "r4", "2024-06-20", "A", 4)),
		"TeamPlayer": []byte(today + "r1,2024-06-01T00:00:00+00:00,A," + leagueID(1) + ",Team A\nr2,2024-06-01T00:00:00+00:00,B," + leagueID(2) + ",Team B\n" +
			"r7,2024-12-01T00:00:00+00:00,B," + leagueID(7) + ",Team B\n"),
		// Season 2. Its time is mistyped as in January; it was entered on December 2 and played on the 1st.
		"Match": []byte(match + "m4,2024-12-02T00:00:00+00:00,2024-01-12T01:00:00+00:00,12/01/2024,A,B,Loss,Completed\n"),
	}
	return []leagueSeason{{Season: "2", Start: "2024-11-04"}, {Season: "1", Start: "2024-06-10", Finals: "2024-09-15", Champion: "Team A", Finalist: "Team B"}},
		[]leagueRecords{old, live}
}

func TestLeagueRoster_WhoPlayedAndWhoWon(t *testing.T) {
	seasons, sheets := leagueForTest()
	got, err := buildLeagueRoster(seasons, sheets, nil, func(s string) { t.Error(s) })
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string][]string{
		"1": {"player": {leagueID(1), leagueID(2), leagueID(6)}, "champion": {leagueID(1), leagueID(4)}, "finalist": {leagueID(2), leagueID(6)}},
		"2": {"player": {leagueID(1), leagueID(2), leagueID(7)}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	// What it writes is a roster the catalogue takes.
	b, _ := json.Marshal(got)
	if _, err := parseLeagueRoster(b); err != nil {
		t.Error(err)
	}
	seasons[1].Finalist = "Team X"
	if _, err := buildLeagueRoster(seasons, sheets, nil, nil); err == nil {
		t.Error("a finalist nobody knows was let through")
	}
	sheets[1]["TeamPlayerHistory"] = []byte("<html>Sign in</html>\n<p>\n")
	if _, err := buildLeagueRoster(seasons, sheets, nil, nil); err == nil {
		t.Error("a page that is not the records was let through")
	}
}

func TestLeagueRoster_NextSeasonComesFromTheSite(t *testing.T) {
	seasons, sheets := leagueForTest()
	site := []byte(`{"SEASON": {"name": "Season 3", "start": "2025-04-07"}, "DB_SEASONS": [{"name": "Season 1", "start": "2020-01-01"}, {"name": "Break", "start": "2023-01-01"}],
		"CHAMPIONS": [{"title": "Season 1", "team": "Team C", "runnerUp": "Team C"}, {"title": "Season 2", "team": "New Name", "runnerUp": "Nobody"}],
		"BRACKETS": [{"key": "finals", "name": "Season 2 Finals", "end": "2025-02-23"}], "TEAM_ALIASES": {"team b": "New Name"}}`)
	all, aliases, err := addSiteSeasons(seasons, site)
	if err != nil || len(all) != 3 || all[1].Start != "2024-06-10" || all[1].Champion != "Team A" {
		t.Fatalf("%+v %v", all, err)
	}
	var problems []string
	got, err := buildLeagueRoster(all, sheets, aliases, func(s string) { problems = append(problems, s) })
	if err != nil || !reflect.DeepEqual(got["2"]["champion"], []string{leagueID(2), leagueID(7)}) || got["2"]["finalist"] != nil || len(problems) != 1 {
		t.Errorf("%v %v %v", got["2"], problems, err)
	}
}

func TestLeagueRoster_ReachesThePlayers(t *testing.T) {
	_, sheets := leagueForTest()
	asked := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := 0
		if strings.Contains(r.URL.Path, "live") {
			at = 1
		}
		for tab, gid := range leagueTabs {
			if r.URL.Query().Get("gid") == gid {
				asked[fmt.Sprint(at, tab)]++
				_, _ = w.Write(sheets[at][tab])
			}
		}
	}))
	defer srv.Close()
	l, write := catalogForTest(t, "")
	write("items.json", emlItems)
	write("leagues/eml.json", `{"sheets": [{"id": "archive-0123456789012", "frozen": true}, {"id": "live-0123456789012345"}],
		"seasons": [{"season": "1", "start": "2024-06-10", "finals": "2024-09-15", "champion": "Team A", "finalist": "Team B"}, {"season": "2", "start": "2024-11-04"}]}`)
	ctx, s := context.Background(), newLeagueSync(l.dir, l.logger)
	s.sheets = srv.URL + "/"
	if err := s.one(ctx, "eml"); err != nil {
		t.Fatal(err)
	}
	l.reload(ctx, time.Now())
	for n, want := range map[int]string{1: "eml_s1 eml_s1_finalist eml_s1_champion eml_s2 free", 2: "eml_s1 eml_s1_finalist eml_s2 free", 3: "free", 5: "free", 7: "eml_s2 free"} {
		if got := ownedOf(t, leagueID(n)); got != want {
			t.Errorf("player %d owns %q, want %q", n, got, want)
		}
	}
	// By hand on top: one it missed, one who must not have it.
	write("rosters/eml.manual.json", `{"1": {"champion": ["`+leagueID(3)+`"], "removed": ["`+leagueID(1)+`"]}}`)
	l.reload(ctx, time.Now())
	if a, b := ownedOf(t, leagueID(3)), ownedOf(t, leagueID(1)); a != "eml_s1 eml_s1_finalist eml_s1_champion free" || b != "eml_s2 free" {
		t.Errorf("by hand: %q and %q", a, b)
	}
	// Someone new plays; the archive is not asked again.
	sheets[1]["TeamPlayer"] = append(sheets[1]["TeamPlayer"], []byte("r8,2024-11-30T00:00:00+00:00,A,"+leagueID(8)+",Team A\n")...)
	if err := s.one(ctx, "eml"); err != nil {
		t.Fatal(err)
	}
	l.reload(ctx, time.Now())
	if got := ownedOf(t, leagueID(8)); got != "eml_s2 free" || asked["0Match"] != 1 || asked["1Match"] != 2 {
		t.Errorf("new player owns %q, asked %v", got, asked)
	}
	// Records that lost most of it change nothing.
	many := map[string]map[string][]string{"1": {"player": {}}}
	for n := range 60 {
		many["1"]["player"] = append(many["1"]["player"], fmt.Sprintf("3000000000000000%02d", n))
	}
	b, _ := json.Marshal(many)
	write("rosters/eml.json", string(b))
	if err := s.one(ctx, "eml"); err == nil {
		t.Error("60 players lost their items at once")
	}
	if now, _ := os.ReadFile(filepath.Join(l.dir, "rosters", "eml.json")); string(now) != string(b) {
		t.Error("the roster was overwritten")
	}
}

// With EML_LIVE=<folder with leagues/eml.json>: the real records.
func TestLeagueRoster_RealRecords(t *testing.T) {
	dir := os.Getenv("EML_LIVE")
	if dir == "" {
		t.Skip("EML_LIVE is not set")
	}
	l, _ := catalogForTest(t, "")
	if err := newLeagueSync(dir, l.logger).one(context.Background(), "eml"); err != nil {
		t.Fatal(err)
	}
}
