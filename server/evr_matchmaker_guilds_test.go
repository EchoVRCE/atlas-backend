package server

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// Two guilds that search in the same mode at the same time: every match of a round is of one guild, which is what the lobby
// builder asks of it (groupIDFromEntrants), and no player is left out because the other guild searches too.
func TestMatchmakerGuilds_TwoGuildsSearchingTogether(t *testing.T) {
	for _, tc := range []struct {
		name      string
		perGuild  int
		wantSizes []int
	}{
		{"four and four", 4, []int{4, 4}},
		{"eight and eight", 8, []int{8, 8}},
		{"twelve and twelve", 12, []int{4, 4, 8, 8}},
	} {
		for _, mode := range []string{"echo_arena", "echo_combat"} {
			t.Run(tc.name+" in "+mode, func(t *testing.T) {
				logger := loggerForTest(t)
				matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
				defer cleanup()
				wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))

				for i := range tc.perGuild {
					for _, guild := range []string{"guild-one", "guild-two"} {
						addIntegrationProcessorTicketWithProps(t, matchmaker, fmt.Sprintf("%s-%02d", guild, i), map[string]string{"group_id": guild, "game_mode": mode}, nil)
					}
				}

				matched, _ := runProcessorCycle(matchmaker)
				if diff := cmp.Diff(tc.wantSizes, matchedGroupSizes(matched)); diff != "" {
					t.Errorf("match sizes (-want +got):\n%s", diff)
				}
				for i, entrants := range matched {
					if _, err := (&LobbyBuilder{}).groupIDFromEntrants(entrants); err != nil {
						t.Errorf("match %d of %d players is refused by the lobby builder: %v", i, len(entrants), err)
					}
				}
			})
		}
	}
}
