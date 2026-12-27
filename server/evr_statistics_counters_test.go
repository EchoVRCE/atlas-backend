package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

type sentStat struct {
	Count int64   `json:"cnt"`
	Value float64 `json:"val"`
}

// sentStats reads the player's stats from the boards and returns them as the game receives them.
func sentStats(t *testing.T, nk *combatBoardNK, daily evr.Symbol) map[string]map[string]sentStat {
	t.Helper()
	db := sql.OpenDB(combatBoardDB{nk: nk})
	t.Cleanup(func() { db.Close() })
	stats, _, err := PlayerStatisticsGetID(context.Background(), db, nk, combatTestUserID, combatTestGroupID, nil, daily)
	require.NoError(t, err)
	data, err := json.Marshal(stats)
	require.NoError(t, err)
	out := map[string]map[string]sentStat{}
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

func seedStat(t *testing.T, nk *combatBoardNK, mode evr.Symbol, stat string, r evr.ResetSchedule, v float64) {
	t.Helper()
	score, subscore, err := Float64ToScore(v)
	require.NoError(t, err)
	set := 2
	_, err = nk.LeaderboardRecordWrite(context.Background(), StatisticBoardID(combatTestGroupID, mode, stat, r), combatTestUserID, "synthetic-player", score, subscore, nil, &set)
	require.NoError(t, err)
}

// A player whose arena matches came in through the remote logs has no GamesPlayed row: that path never writes
// one. Their counters were sent with a count of 0, which the profile's JSON leaves out, so the game got early
// quits and averages but no wins, losses, goals or saves. The game adds up wins, losses and ties for its games
// played, and so showed the early quits (sent as ties) there as well.
func TestPlayerStatistics_CountersReachTheGameWithoutAGamesPlayedRow(t *testing.T) {
	nk := newCombatBoardNK(&MatchLabel{})
	want := map[string]float64{
		"ArenaWins": 751, "ArenaLosses": 381, "EarlyQuits": 168, "Goals": 1347, "Saves": 367, "Assists": 604, "Points": 3427, "Stuns": 10510, "HighestPoints": 21,
	}
	for stat, v := range want {
		seedStat(t, nk, evr.ModeArenaPublic, stat, evr.ResetScheduleAllTime, v)
	}

	arena := sentStats(t, nk, 0)["arena"]
	for stat, v := range want {
		require.Contains(t, arena, stat)
		require.InDelta(t, v, arena[stat].Value, 1e-6, stat)
		require.Equal(t, int64(1132), arena[stat].Count, "%s counts the games", stat)
	}
	require.InDelta(t, 168, arena["ArenaTies"].Value, 1e-6)
	require.InDelta(t, 1132, arena["GamesPlayed"].Value, 1e-6)
}

// Quits alone, no finished match: there is still something to show, so it is sent.
func TestPlayerStatistics_CountersAreSentBeforeTheFirstFinishedMatch(t *testing.T) {
	nk := newCombatBoardNK(&MatchLabel{})
	seedStat(t, nk, evr.ModeArenaPublic, "EarlyQuits", evr.ResetScheduleAllTime, 2)
	seedStat(t, nk, evr.ModeArenaPublic, "Goals", evr.ResetScheduleAllTime, 3)

	arena := sentStats(t, nk, 0)["arena"]
	require.Equal(t, sentStat{Count: 1, Value: 3}, arena["Goals"])
	require.Equal(t, sentStat{Count: 1, Value: 2}, arena["EarlyQuits"])
	require.NotContains(t, arena, "ArenaWins", "a stat the player does not have is still left out")
}

// Each schedule counts its own games, and a GamesPlayed row left behind by another game server's matches does
// not hide the wins and losses that came in since.
func TestPlayerStatistics_CountsComeFromTheSameModeAndSchedule(t *testing.T) {
	nk := newCombatBoardNK(&MatchLabel{})
	seedStat(t, nk, evr.ModeArenaPublic, "ArenaWins", evr.ResetScheduleAllTime, 60)
	seedStat(t, nk, evr.ModeArenaPublic, "ArenaLosses", evr.ResetScheduleAllTime, 40)
	seedStat(t, nk, evr.ModeArenaPublic, "GamesPlayed", evr.ResetScheduleAllTime, 2)
	seedStat(t, nk, evr.ModeArenaPublic, "ArenaWins", evr.ResetScheduleDaily, 3)
	seedStat(t, nk, evr.ModeCombatPublic, "CombatLosses", evr.ResetScheduleAllTime, 5)
	seedStat(t, nk, evr.ModeCombatPublic, "CombatKills", evr.ResetScheduleAllTime, 9)

	sent := sentStats(t, nk, evr.ModeArenaPublic)
	require.Equal(t, sentStat{Count: 100, Value: 60}, sent["arena"]["ArenaWins"])
	require.Equal(t, sentStat{Count: 5, Value: 9}, sent["combat"]["CombatKills"])
	daily := evr.StatisticsGroup{Mode: evr.ModeArenaPublic, ResetSchedule: evr.ResetScheduleDaily}
	require.Equal(t, sentStat{Count: 3, Value: 3}, sent[daily.String()]["ArenaWins"])
}

func TestServerProfileLostCounters(t *testing.T) {
	for name, tc := range map[string]struct {
		profile string
		want    bool
	}{
		"arena without wins and losses":  {`{"stats":{"arena":{"GamesPlayed":{"val":1132},"ArenaTies":{"val":168}}}}`, true},
		"combat without wins and losses": {`{"stats":{"arena":{"GamesPlayed":{"val":0}},"combat":{"GamesPlayed":{"val":4}}}}`, true},
		"only wins":                      {`{"stats":{"arena":{"GamesPlayed":{"val":2},"ArenaWins":{"val":2}}}}`, false},
		"only losses":                    {`{"stats":{"combat":{"GamesPlayed":{"val":2},"CombatLosses":{"val":2}}}}`, false},
		"no games":                       {`{"stats":{"arena":{"GamesPlayed":{"val":0},"Level":{"val":1}}}}`, false},
		"no stats":                       {`{}`, false},
		"unreadable":                     {`[`, false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, serverProfileLostCounters(json.RawMessage(tc.profile)))
		})
	}
}

// profileIndexNK answers the server profile index with one stored profile, and fails every account read.
type profileIndexNK struct {
	*combatBoardNK
	stored string
}

func (n *profileIndexNK) StorageIndexList(context.Context, string, string, string, int, []string, string) (*api.StorageObjects, string, error) {
	return &api.StorageObjects{Objects: []*api.StorageObject{{UserId: combatTestUserID, Value: n.stored}}}, "", nil
}

func (n *profileIndexNK) AccountGetId(context.Context, string) (*api.Account, error) {
	return nil, errors.New("no account")
}

// A stored profile that lost its counters is made again. When that fails, the stored one is still the answer:
// it has the player's name and looks, which is more than an error has.
func TestServerProfileLoadByXPID_DamagedProfileIsServedWhenItCannotBeMadeAgain(t *testing.T) {
	nk := &profileIndexNK{combatBoardNK: newCombatBoardNK(&MatchLabel{}),
		stored: `{"xplatformid":"OVR-ORG-900000000000000998","profile":{"displayname":"synthetic-player","stats":{"arena":{"GamesPlayed":{"val":7}}}}}`}
	xpID := evr.EvrId{PlatformCode: evr.OVR_ORG, AccountId: 900000000000000998}

	data, userID, err := ServerProfileLoadByXPID(context.Background(), loggerForTest(t), stubDB(t), nk, xpID, uuid.Nil.String(), nil, 0)
	require.NoError(t, err)
	require.Equal(t, combatTestUserID, userID)
	require.Contains(t, string(data), "synthetic-player")
}

// deviceBoardDB is combatBoardDB that also knows whose device an XPID is.
type deviceBoardDB struct{ combatBoardDB }

func (c deviceBoardDB) Connect(context.Context) (driver.Conn, error) {
	return deviceBoardConn{combatBoardConn(c.combatBoardDB)}, nil
}

type deviceBoardConn struct{ combatBoardConn }

func (c deviceBoardConn) Prepare(query string) (driver.Stmt, error) {
	if strings.Contains(query, "FROM user_device") {
		return deviceStmt{}, nil
	}
	return c.combatBoardConn.Prepare(query)
}

type deviceStmt struct{ combatBoardStmt }

func (deviceStmt) Query([]driver.Value) (driver.Rows, error) {
	return &deviceRows{combatBoardRows{data: [][]driver.Value{{combatTestUserID}}}}, nil
}

type deviceRows struct{ combatBoardRows }

func (*deviceRows) Columns() []string { return []string{"user_id"} }

// profileAccountNK is profileIndexNK with an account to make the profile from.
type profileAccountNK struct{ *profileIndexNK }

func (n profileAccountNK) AccountGetId(context.Context, string) (*api.Account, error) {
	return &api.Account{User: &api.User{Id: combatTestUserID, Username: "synthetic-player", Metadata: `{"active_group_id":"` + combatTestGroupID + `"}`}, Wallet: "{}"}, nil
}

// What another player sees of someone whose stored profile lost its counters: the counters, from the boards.
func TestServerProfileLoadByXPID_DamagedProfileIsMadeAgain(t *testing.T) {
	nk := profileAccountNK{&profileIndexNK{combatBoardNK: newCombatBoardNK(&MatchLabel{}),
		stored: `{"xplatformid":"OVR-ORG-900000000000000997","profile":{"displayname":"synthetic-player","stats":{"arena":{"GamesPlayed":{"val":113}}}}}`}}
	seedStat(t, nk.combatBoardNK, evr.ModeArenaPublic, "ArenaWins", evr.ResetScheduleAllTime, 75)
	seedStat(t, nk.combatBoardNK, evr.ModeArenaPublic, "ArenaLosses", evr.ResetScheduleAllTime, 38)
	seedStat(t, nk.combatBoardNK, evr.ModeArenaPublic, "Goals", evr.ResetScheduleAllTime, 134)
	db := sql.OpenDB(deviceBoardDB{combatBoardDB{nk: nk.combatBoardNK}})
	t.Cleanup(func() { db.Close() })
	xpID := evr.EvrId{PlatformCode: evr.OVR_ORG, AccountId: 900000000000000997}

	data, userID, err := ServerProfileLoadByXPID(context.Background(), loggerForTest(t), db, nk, xpID, combatTestGroupID, []evr.Symbol{evr.ModeArenaPublic}, 0)
	require.NoError(t, err)
	require.Equal(t, combatTestUserID, userID)
	require.False(t, serverProfileLostCounters(data))
	var profile struct {
		Stats map[string]map[string]sentStat `json:"stats"`
	}
	require.NoError(t, json.Unmarshal(data, &profile))
	require.InDelta(t, 75, profile.Stats["arena"]["ArenaWins"].Value, 1e-6)
	require.InDelta(t, 38, profile.Stats["arena"]["ArenaLosses"].Value, 1e-6)
	require.InDelta(t, 134, profile.Stats["arena"]["Goals"].Value, 1e-6)
}
