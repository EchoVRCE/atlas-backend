package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A kick must follow suspension inheritance downwards (parent to child) only.
// It previously followed it upwards, so a child guild's enforcer could remove a
// player from a match in a parent guild where they had no authority.
func TestEnforcementKickGroupIDs(t *testing.T) {
	const parent, child, grandchild, unrelated = "parent", "child", "grandchild", "unrelated"

	// child inherits from parent; grandchild inherits from child.
	childrenByParent := map[string][]string{
		parent: {child},
		child:  {grandchild},
	}

	tests := []struct {
		name      string
		groupID   string
		suspended bool
		children  map[string][]string
		want      []string
	}{
		{"suspension in parent reaches direct children only", parent, true, childrenByParent, []string{parent, child}},
		{"suspension in child never reaches parent", child, true, childrenByParent, []string{child, grandchild}},
		{"plain kick in parent stays in parent", parent, false, childrenByParent, []string{parent}},
		{"plain kick in child stays in child", child, false, childrenByParent, []string{child}},
		{"guild without inheritance", unrelated, true, childrenByParent, []string{unrelated}},
		{"registry unavailable", parent, true, nil, []string{parent}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := enforcementKickGroupIDs(tt.groupID, tt.suspended, tt.children, nil)
			assert.ElementsMatch(t, tt.want, got)

			if !tt.suspended {
				return
			}
			// The kick scope must agree with where the join check blocks them.
			journal := NewGuildEnforcementJournal("user")
			journal.AddRecord(tt.groupID, "enforcer", "", "notice", "", false, false, time.Hour)
			active, err := CheckEnforcementSuspensions(GuildEnforcementJournalList{"user": journal}, tt.children, nil)
			require.NoError(t, err)
			blocked := make([]string, 0, len(active))
			for id := range active {
				blocked = append(blocked, id)
			}
			assert.ElementsMatch(t, blocked, got)
		})
	}
}
