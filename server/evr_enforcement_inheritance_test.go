package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	inhSource = "source"
	inhChild  = "child"
	inhUser   = "user"
)

func inhReviewRequired(string) bool { return true }

// inhActive returns the suspension that applies in groupID for a mode, if any.
func inhActive(t *testing.T, j *GuildEnforcementJournal, groupID string, mode evr.Symbol, reviewRequired func(string) bool) (GuildEnforcementRecord, bool) {
	t.Helper()
	active, err := CheckEnforcementSuspensions(GuildEnforcementJournalList{j.UserID: j}, map[string][]string{inhSource: {inhChild}}, reviewRequired)
	require.NoError(t, err)
	r, ok := active[groupID][mode]
	return r, ok
}

func inhSuspend(j *GuildEnforcementJournal, allowPrivate bool, d time.Duration) GuildEnforcementRecord {
	return j.AddRecord(inhSource, "enforcer", "", "notice", "secret", false, allowPrivate, d)
}

func inhReview(t *testing.T, j *GuildEnforcementJournal, recordID string, approve bool) {
	t.Helper()
	_, err := j.reviewInheritedSuspension(inhChild, []string{inhSource}, recordID, approve, "mod", "", "")
	require.NoError(t, err)
}

func TestInheritedSuspension_AppliesOnlyOnceApproved(t *testing.T) {
	j := NewGuildEnforcementJournal(inhUser)
	r := inhSuspend(j, false, time.Hour)

	_, ok := inhActive(t, j, inhChild, evr.ModeArenaPublic, nil)
	assert.True(t, ok, "without review it applies automatically")
	_, ok = inhActive(t, j, inhChild, evr.ModeArenaPublic, inhReviewRequired)
	assert.False(t, ok, "pending must not apply")

	inhReview(t, j, r.ID, true)
	_, ok = inhActive(t, j, inhChild, evr.ModeArenaPublic, inhReviewRequired)
	assert.True(t, ok, "approved must apply")

	inhReview(t, j, r.ID, false)
	_, ok = inhActive(t, j, inhChild, evr.ModeArenaPublic, inhReviewRequired)
	assert.False(t, ok, "a decision can be reversed")
	_, ok = inhActive(t, j, inhChild, evr.ModeArenaPublic, nil)
	assert.False(t, ok, "a rejection holds even if the guild stops requiring review")

	_, ok = inhActive(t, j, inhSource, evr.ModeArenaPublic, inhReviewRequired)
	assert.True(t, ok, "the source guild is never affected")
}

func TestInheritedSuspension_ApprovalDoesNotCoverHarsherTerms(t *testing.T) {
	j := NewGuildEnforcementJournal(inhUser)
	r := inhSuspend(j, true, time.Hour)
	inhReview(t, j, r.ID, true)

	j.EditRecord(inhSource, r.ID, "enforcer", "", r.Expiry.Add(24*time.Hour), "notice", "", false)

	got, ok := inhActive(t, j, inhChild, evr.ModeArenaPublic, inhReviewRequired)
	require.True(t, ok, "making it harsher must not lift the approved suspension")
	assert.True(t, got.Expiry.Equal(r.Expiry), "the approved expiry still applies")
	_, ok = inhActive(t, j, inhChild, evr.ModeArenaPrivate, inhReviewRequired)
	assert.False(t, ok, "private lobbies stay allowed as approved")

	rows, _ := j.inheritedSuspensions(inhChild, []string{inhSource}, true, nil)
	require.Len(t, rows, 1)
	assert.Equal(t, InheritedSuspensionPending, rows[0].Status, "the change needs review")
	assert.True(t, rows[0].Applies)

	inhReview(t, j, r.ID, true)
	_, ok = inhActive(t, j, inhChild, evr.ModeArenaPrivate, inhReviewRequired)
	assert.True(t, ok, "approving again accepts the new terms")
}

func TestInheritedSuspension_LenientChangesFollowTheSource(t *testing.T) {
	j := NewGuildEnforcementJournal(inhUser)
	r := inhSuspend(j, false, time.Hour)
	inhReview(t, j, r.ID, true)
	j.VoidRecord(inhSource, r.ID, "enforcer", "", "")

	_, ok := inhActive(t, j, inhChild, evr.ModeArenaPublic, inhReviewRequired)
	assert.False(t, ok, "lifting it in the source guild lifts it here")
}

// The source guild's longest suspension used to be the only one considered.
func TestInheritedSuspension_PendingOrVoidedDoesNotHideShorterOne(t *testing.T) {
	j := NewGuildEnforcementJournal(inhUser)
	short := inhSuspend(j, false, time.Hour)
	long := inhSuspend(j, false, 48*time.Hour)

	inhReview(t, j, short.ID, true)
	got, ok := inhActive(t, j, inhChild, evr.ModeArenaPublic, inhReviewRequired)
	require.True(t, ok)
	assert.Equal(t, short.ID, got.ID)

	j.VoidRecord(inhChild, long.ID, "mod", "", "")
	got, ok = inhActive(t, j, inhChild, evr.ModeArenaPublic, nil)
	require.True(t, ok)
	assert.Equal(t, short.ID, got.ID)
}

func TestReviewInheritedSuspension_Refusals(t *testing.T) {
	j := NewGuildEnforcementJournal(inhUser)
	r := inhSuspend(j, false, time.Hour)
	other := j.AddRecord("unrelated", "enforcer", "", "n", "", false, false, time.Hour)
	own := j.AddRecord(inhChild, "enforcer", "", "n", "", false, false, time.Hour)
	expired := inhSuspend(j, false, -time.Hour)
	voided := inhSuspend(j, false, time.Hour)
	j.VoidRecord(inhChild, voided.ID, "mod", "", "")

	for name, id := range map[string]string{
		"not a source guild": other.ID, "own record": own.ID, "expired": expired.ID, "voided here": voided.ID, "unknown": "nope",
	} {
		_, err := j.reviewInheritedSuspension(inhChild, []string{inhChild, inhSource}, id, true, "mod", "", "")
		assert.Error(t, err, name)
	}
	assert.Empty(t, j.InheritanceReviews)
	_, err := j.reviewInheritedSuspension(inhChild, []string{inhSource}, r.ID, true, "mod", "", "")
	assert.NoError(t, err)
}

func TestMergeStored_KeepsLatestInheritanceReview(t *testing.T) {
	now := time.Now().UTC()
	review := func(id string, approved bool, at time.Time) InheritedSuspensionReview {
		return InheritedSuspensionReview{GroupID: inhChild, RecordID: id, Approved: approved, ReviewedAt: at}
	}
	stored, local := NewGuildEnforcementJournal(inhUser), NewGuildEnforcementJournal(inhUser)
	stored.setInheritanceReview(review("only-stored", true, now))
	stored.setInheritanceReview(review("stored-newer", false, now.Add(time.Second)))
	local.setInheritanceReview(review("stored-newer", true, now))
	stored.setInheritanceReview(review("tie", false, now))
	local.setInheritanceReview(review("tie", true, now))
	local.setInheritanceReview(review("only-local", true, now))

	local.mergeStored(stored)
	got := local.InheritanceReviews[inhChild]
	require.Len(t, got, 4)
	assert.True(t, got["only-stored"].Approved)
	assert.False(t, got["stored-newer"].Approved)
	assert.True(t, got["tie"].Approved)
}

func TestEnforcementKickGroupIDs_SkipsGuildsThatReview(t *testing.T) {
	children := map[string][]string{inhSource: {inhChild, "auto"}}
	got := enforcementKickGroupIDs(inhSource, true, children, func(id string) bool { return id == inhChild })
	assert.Equal(t, []string{inhSource, "auto"}, got)
}

// inhNK serves guilds and journals, with a real storage index behind the list.
type inhNK struct {
	runtime.NakamaModule
	groups  map[string]string // groupID -> metadata JSON
	objects map[string]*api.StorageObject
	index   StorageIndex
}

func (n *inhNK) GroupsGetId(_ context.Context, ids []string) ([]*api.Group, error) {
	groups := make([]*api.Group, 0, len(ids))
	for _, id := range ids {
		if md, ok := n.groups[id]; ok {
			groups = append(groups, &api.Group{Id: id, LangTag: GuildGroupLangTag, Metadata: md})
		}
	}
	return groups, nil
}

func (n *inhNK) AccountGetId(_ context.Context, userID string) (*api.Account, error) {
	return &api.Account{User: &api.User{Id: userID}, CustomId: "discord-" + userID}, nil
}

func (n *inhNK) StorageRead(_ context.Context, reads []*runtime.StorageRead) ([]*api.StorageObject, error) {
	objs := make([]*api.StorageObject, 0, len(reads))
	for _, r := range reads {
		if o, ok := n.objects[r.UserID+r.Collection+r.Key]; ok {
			objs = append(objs, o)
		}
	}
	return objs, nil
}

func (n *inhNK) StorageWrite(ctx context.Context, writes []*runtime.StorageWrite) ([]*api.StorageObjectAck, error) {
	acks := make([]*api.StorageObjectAck, 0, len(writes))
	for _, w := range writes {
		o := charObject(w.UserID, w.Collection, w.Key, w.Value, time.Now())
		n.objects[w.UserID+w.Collection+w.Key] = o
		n.index.Write(ctx, []*api.StorageObject{o})
		acks = append(acks, &api.StorageObjectAck{Collection: w.Collection, Key: w.Key, UserId: w.UserID, Version: "v1"})
	}
	return acks, nil
}

func (n *inhNK) MultiUpdate(ctx context.Context, _ []*runtime.AccountUpdate, writes []*runtime.StorageWrite, _ []*runtime.StorageDelete, _ []*runtime.WalletUpdate, _ bool) ([]*api.StorageObjectAck, []*runtime.WalletUpdateResult, error) {
	acks, err := n.StorageWrite(ctx, writes)
	return acks, nil, err
}

func (n *inhNK) StorageIndexList(ctx context.Context, _, name, query string, limit int, order []string, cursor string) (*api.StorageObjects, string, error) {
	hits, _, err := n.index.List(ctx, uuid.Nil, name, query, limit, order, cursor)
	if err != nil {
		return nil, "", err
	}
	// The index holds only indexed fields; production reads the full object.
	full := &api.StorageObjects{}
	for _, h := range hits.Objects {
		full.Objects = append(full.Objects, n.objects[h.UserId+h.Collection+h.Key])
	}
	return full, "", nil
}

func TestInheritedSuspensionRPCs(t *testing.T) {
	ServiceSettingsUpdate(&ServiceSettingsData{DiscordBotUserID: "bot"})
	newID := func() string { return uuid.Must(uuid.NewV4()).String() }
	source, child, unrelated := newID(), newID(), newID()
	mod, outsider, player, bystander := newID(), newID(), newID(), newID()
	ctx := context.Background()

	setup := func(t *testing.T, restrictSourceNotes bool) (*inhNK, GuildEnforcementRecord) {
		meta := (&GuildEnforcementJournal{}).StorageIndexes()[0]
		nk := &inhNK{
			objects: map[string]*api.StorageObject{},
			index:   charNode(t, nil, charIndexSpec{name: meta.Name, collection: meta.Collection, key: meta.Key, fields: meta.Fields, maxEntries: 100, indexOnly: true}),
			groups: map[string]string{
				source:    fmt.Sprintf(`{"restrict_enforcer_note_visibility":%t}`, restrictSourceNotes),
				unrelated: `{}`,
				child:     fmt.Sprintf(`{"roles":{"moderator":"modrole"},"suspension_inheritence_group_ids":[%q],"require_inherited_suspension_review":true}`, source),
			},
		}
		for id := range nk.groups {
			state := &GuildGroupState{GroupID: id}
			if id == child {
				state.RoleCache = map[string]map[string]bool{"modrole": {mod: true, player: true}}
			}
			require.NoError(t, StorableWrite(ctx, nk, "bot", state))
		}
		j := NewGuildEnforcementJournal(player)
		record := j.AddRecordWithOptions(source, "enforcer", "", "notice", "mod notes", "", false, false, false, time.Hour, "reporter", "", "report")
		j.EditRecord(source, record.ID, "enforcer", "", record.Expiry, "notice 2", "mod notes", false)
		j.AddRecord(unrelated, "enforcer", "", "private", "", false, false, time.Hour)
		require.NoError(t, SyncJournalAndProfile(ctx, nk, player, j))
		b := NewGuildEnforcementJournal(bystander)
		b.AddRecord(unrelated, "enforcer", "", "private", "", false, false, time.Hour)
		require.NoError(t, SyncJournalAndProfile(ctx, nk, bystander, b))
		return nk, record
	}
	as := func(userID string) context.Context {
		return WithUserPermissions(context.WithValue(ctx, runtime.RUNTIME_CTX_USER_ID, userID), &UserPermissions{}) //nolint:staticcheck
	}
	list := func(t *testing.T, nk *inhNK, include bool) EnforcementJournalListResponse {
		out, err := EnforcementJournalListRPC(as(mod), &testLogger{t}, nil, nk, fmt.Sprintf(`{"group_id":%q,"include_inherited":%t}`, child, include))
		require.NoError(t, err)
		var resp EnforcementJournalListResponse
		require.NoError(t, json.Unmarshal([]byte(out), &resp))
		return resp
	}
	review := func(nk *inhNK, userID, recordID, action string) error {
		_, err := EnforcementInheritedReviewRPC(as(userID), &testLogger{t}, nil, nk,
			fmt.Sprintf(`{"group_id":%q,"target_user_id":%q,"record_id":%q,"action":%q,"notes":"why"}`, child, player, recordID, action))
		return err
	}

	t.Run("list then approve", func(t *testing.T) {
		nk, record := setup(t, false)
		assert.Empty(t, list(t, nk, false).Journals, "not requested, not returned")

		resp := list(t, nk, true)
		assert.True(t, resp.InheritedReviewRequired)
		require.Len(t, resp.Inherited, 1)
		assert.Equal(t, InheritedSuspensionPending, resp.Inherited[0].Status)
		require.Len(t, resp.Journals, 1)
		assert.Equal(t, []string{source}, slices.Collect(maps.Keys(resp.Journals[0].RecordsByGroupID)), "other guilds' records must not leak")
		got := resp.Journals[0].RecordsByGroupID[source][0]
		assert.Equal(t, "mod notes", got.AuditorNotes)
		assert.Equal(t, "reporter", got.ReporterUserID)
		assert.NotEmpty(t, got.EditLog)

		require.NoError(t, review(nk, mod, record.ID, "approve"))
		resp = list(t, nk, true)
		require.Len(t, resp.Inherited, 1)
		assert.Equal(t, InheritedSuspensionApproved, resp.Inherited[0].Status)
		assert.True(t, resp.Inherited[0].Applies)
		require.NotNil(t, resp.Inherited[0].Review)
		assert.Equal(t, mod, resp.Inherited[0].Review.ReviewerUserID)
		assert.Equal(t, "why", resp.Inherited[0].Review.Notes)
	})

	t.Run("refusals", func(t *testing.T) {
		nk, record := setup(t, false)
		assert.Error(t, review(nk, outsider, record.ID, "approve"), "not an enforcer")
		assert.Error(t, review(nk, player, record.ID, "reject"), "own suspension")
		assert.Error(t, review(nk, mod, record.ID, "maybe"), "unknown action")
		assert.Equal(t, InheritedSuspensionPending, list(t, nk, true).Inherited[0].Status)
	})

	t.Run("source guild hides notes", func(t *testing.T) {
		nk, _ := setup(t, true)
		got := list(t, nk, true).Journals[0].RecordsByGroupID[source][0]
		assert.Empty(t, got.AuditorNotes)
		assert.Empty(t, got.EditLog)
		assert.Equal(t, "reporter", got.ReporterUserID)
	})
}
