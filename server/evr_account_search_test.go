package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// searchNK is a server with a real display name index, which counts the pages read from it.
type searchNK struct {
	*noticeNK
	index StorageIndex
	pages int
}

func (n *searchNK) StorageIndexList(ctx context.Context, _, name, query string, limit int, order []string, cursor string) (*api.StorageObjects, string, error) {
	n.pages++
	return n.index.List(ctx, uuid.Nil, name, query, limit, order, cursor)
}

func newSearchNK(t *testing.T, nk *noticeNK) *searchNK {
	t.Helper()
	// Index-only and with the whole history, for a hit to come back without a database.
	return &searchNK{noticeNK: nk, index: charNode(t, nil, charIndexSpec{
		name: DisplayNameHistoryCacheIndex, collection: DisplayNameCollection, key: DisplayNameHistoryKey,
		fields: []string{"active", "cache", "reserves", "username", "history"}, maxEntries: 1000000, indexOnly: true,
	})}
}

// player stores a player who used the names, the latest first and a minute apart, up to the time.
func (n *searchNK) player(t *testing.T, at time.Time, username string, names ...string) string {
	t.Helper()
	h := NewDisplayNameHistory()
	h.Username = username
	h.Histories["guild"] = map[string]time.Time{}
	for i, name := range names {
		h.Histories["guild"][name] = at.Add(-time.Duration(i) * time.Minute)
	}
	value, err := json.Marshal(h)
	require.NoError(t, err)
	id := newUserID()
	_, _ = n.index.Write(context.Background(), []*api.StorageObject{charObject(id, DisplayNameCollection, DisplayNameHistoryKey, string(value), at)})
	return id
}

func (n *searchNK) search(ctx context.Context, payload string) ([]DisplayNameMatchItem, error) {
	out, err := AccountSearchRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), nil, n, payload)
	if err != nil {
		return nil, err
	}
	var r AccountSearchResponse
	err = json.Unmarshal([]byte(out), &r)
	return r.DisplayNameMatchList, err
}

func searchCtx(userID string, operator bool) context.Context {
	return WithUserPermissions(context.WithValue(context.Background(), runtime.RUNTIME_CTX_USER_ID, userID), &UserPermissions{IsGlobalOperator: operator}) //nolint:staticcheck // runtime context keys are strings
}

func matchNames(items []DisplayNameMatchItem) []string {
	names := make([]string, 0, len(items))
	for _, i := range items {
		names = append(names, i.DisplayName)
	}
	return names
}

func TestAccountSearchFindsPlayersByPartOfAName(t *testing.T) {
	nk := newSearchNK(t, nil)
	ctx, now := searchCtx(newUserID(), true), time.Now().UTC().Truncate(time.Second)

	inside := nk.player(t, now, "someone", "EchoFoxy", "Other")
	nk.player(t, now.Add(-3*time.Hour), "exact", "Fox")
	nk.player(t, now.Add(-2*time.Hour), "starts", "FoxTrot")
	byUsername := nk.player(t, now.Add(-time.Hour), "redfox99", "Latest", "Before")
	nk.player(t, now, "nobody", "Wolf")

	got, err := nk.search(ctx, `{"display_name":"  FOX "}`)
	require.NoError(t, err)
	require.Equal(t, []string{"Fox", "FoxTrot", "EchoFoxy", "Latest"}, matchNames(got), "exact, then at the start, then the latest")
	require.Equal(t, DisplayNameMatchItem{DisplayName: "EchoFoxy", Username: "someone", UserID: inside, GroupID: "guild", UpdatedAt: now}, got[2])
	require.Equal(t, byUsername, got[3].UserID)
	require.Equal(t, "redfox99", got[3].Username)

	got, err = nk.search(ctx, `{"display_name":"nothing"}`)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestAccountSearchSuggestsAtMostTen(t *testing.T) {
	nk := newSearchNK(t, nil)
	ctx, now := searchCtx(newUserID(), true), time.Now()
	for i := range 40 {
		// Their other names do not push the one that matches out of the answer.
		nk.player(t, now.Add(-time.Duration(i+1)*time.Hour), fmt.Sprintf("u%d", i), "aaa", "bbb", "ccc", fmt.Sprintf("My Fox %02d", i))
	}
	nk.player(t, now.Add(-1000*time.Hour), "last", "Fox")

	for payload, want := range map[string]int{`{"display_name":"fox","limit":25}`: 10, `{"display_name":"fox"}`: 10, `{"display_name":"fox","limit":-1}`: 10, `{"display_name":"fox","limit":4}`: 4} {
		nk.pages = 0
		got, err := nk.search(ctx, payload)
		require.NoError(t, err)
		require.Len(t, got, want, payload)
		require.Equal(t, []string{"Fox", "My Fox 00", "My Fox 01", "My Fox 02"}, matchNames(got)[:4], "the exact name is there, whenever it was used")
		require.Equal(t, 1, nk.pages)
	}
}

func TestAccountSearchTakesTheTextLiterally(t *testing.T) {
	nk := newSearchNK(t, nil)
	ctx := searchCtx(newUserID(), true)
	names := []string{`a^^^b`, `a\\\b`, `a///b`, `a...b`, `a***b`, `a+++b`, `a b c d`, `a"""b`, `a:::b`, `a[x]b`, `a(x)b`, `a{2}b`, `a|||b`, `a???b`, `a$$$b`, `a~~~b`, `a---b`, `a&&&b`, `a<1>b`, `a===b`, `a!!!b`, `a@@@b`, `a###b`, `aéüñb`, `a日本語b`}
	for i, name := range names {
		nk.player(t, time.Now(), fmt.Sprintf("u%d", i), name)
	}
	for _, name := range names {
		// All of it, the start, the middle, and the end: a trailing backslash must not escape what follows it.
		r := []rune(name)
		for _, text := range []string{name, string(r[:len(r)-1]), string(r[1:]), string(r[1 : len(r)-1])} {
			payload, err := json.Marshal(AccountSearchRequest{DisplayNamePattern: text})
			require.NoError(t, err)
			got, err := nk.search(ctx, string(payload))
			require.NoError(t, err, text)
			require.Equal(t, []string{name}, matchNames(got), text)
		}
	}
}

func TestAccountSearchRefusesTextThatIsTooShortOrTooLong(t *testing.T) {
	nk := newSearchNK(t, nil)
	for _, text := range []string{"", "ab", " ab ", "日本", strings.Repeat("a", 33)} {
		_, err := nk.search(searchCtx(newUserID(), true), fmt.Sprintf(`{"display_name":%q}`, text))
		code, _ := rpcCode(t, err)
		require.Equal(t, StatusInvalidArgument, code, text)
	}
	require.Zero(t, nk.pages)
	_, err := nk.search(searchCtx(newUserID(), true), fmt.Sprintf(`{"display_name":%q}`, strings.Repeat("a", 32)))
	require.NoError(t, err)
}

func TestAccountSearchIsForModerators(t *testing.T) {
	p, _ := newPortal(t)
	nk := newSearchNK(t, &noticeNK{p.nk, p.guildGroupRegistry})
	nk.player(t, time.Now(), "someone", "EchoFox")
	gg := p.guildGroupRegistry.Get(p.groupA)
	require.NotNil(t, gg)
	gg.RoleMap.Auditor, gg.RoleMap.Enforcer = "auditor", "enforcer"
	gg.State.RoleCache = map[string]map[string]bool{}
	caller := newUserID()
	refused := func() {
		t.Helper()
		_, err := nk.search(searchCtx(caller, false), `{"display_name":"fox"}`)
		code, _ := rpcCode(t, err)
		require.Equal(t, StatusPermissionDenied, code)
	}

	refused()
	for _, role := range []string{gg.RoleMap.Auditor, gg.RoleMap.Enforcer} {
		gg.State.RoleCache[role] = map[string]bool{caller: true}
		got, err := nk.search(searchCtx(caller, false), `{"display_name":"fox"}`)
		require.NoError(t, err)
		require.Len(t, got, 1)
		delete(gg.State.RoleCache, role)
		refused()
	}
	_, err := nk.search(searchCtx(caller, true), `{"display_name":"fox"}`)
	require.NoError(t, err)
	_, err = nk.search(context.Background(), `{"display_name":"fox"}`)
	code, _ := rpcCode(t, err)
	require.Equal(t, StatusPermissionDenied, code)
}

// A pattern that matches everyone reads one page, not every player.
func TestDisplayNameCacheRegexSearchReadsOnePage(t *testing.T) {
	nk := newSearchNK(t, nil)
	now := time.Now()
	for i := range 120 {
		nk.player(t, now.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("u%d", i), fmt.Sprintf("fox%03d", i))
	}
	got, err := DisplayNameCacheRegexSearch(context.Background(), nk, "fox.*", 5)
	require.NoError(t, err)
	require.Equal(t, 1, nk.pages)
	require.Len(t, got, 5)
	require.Equal(t, "fox000", got[0].DisplayName, "the latest names")
}
