package evr

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGameSettingsQuestCombatUnlocked(t *testing.T) {
	defaults := map[string]*GameSettings{
		"NewDefaultGameSettings": NewDefaultGameSettings(),
		"NewGameSettings":        NewGameSettings(ConfigData{}, "live", true, "", false, false, false, false, false),
	}
	for name, gs := range defaults {
		b, err := json.Marshal(gs)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if !strings.Contains(string(b), `"quest_combat_unlocked":true`) {
			t.Errorf("%s: login settings JSON lacks quest_combat_unlocked:true: %s", name, b)
		}
	}
}

// Every match type the game queues needs a matchmaker, or the game crashes on a find for it (0x1401b9485).
func TestDefaultMatchmakersCoverEveryQueuedType(t *testing.T) {
	gs := NewDefaultGameSettings()
	if gs.MatchmakerQueueMode != DefaultMatchmakerQueueMode {
		t.Fatalf("mode = %q", gs.MatchmakerQueueMode)
	}
	covered := map[string]bool{}
	for name, m := range gs.MatchTypeSpecificMatchmakers {
		if !validQueueID(m.QueueID) {
			t.Errorf("%s: queue_id %q is not a valid queue id", name, m.QueueID)
		}
		for _, mt := range m.MatchTypes {
			covered[mt] = true
		}
	}
	for _, mt := range QueuedMatchTypes {
		if !covered[mt] {
			t.Errorf("queued match type %s has no matchmaker", mt)
		}
	}
	// The lobby terminal's FIND ARENA / FIND COMBAT (crash 2026-12-21 when echo_combat had none).
	for _, mt := range []string{"echo_arena", "echo_combat"} {
		if !covered[mt] {
			t.Errorf("public match type %s has no matchmaker: FIND on the terminal crashes the game", mt)
		}
	}
}

// validQueueID mirrors the server's validMatchmakerQueueID: 1..64 of [A-Za-z0-9_.:-].
func validQueueID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}
