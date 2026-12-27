package server

import (
	"encoding/json"
	"slices"
	"testing"
)

// A journal saved before guild_ids existed gets it with its next save: the keys of its records, a guild whose list is
// empty included. tools/enforcement-guild-ids/repair.py writes the same for the journals nobody saves again.
func TestEnforcementJournal_ASaveNamesTheGuildsOfItsRecords(t *testing.T) {
	const old = `{"user_id": "u", "records": {"g2": [{"id": "r3"}], "g1": [{"id": "r1"}, {"id": "r2"}], "g3": []}, "voids": {"g4": {}}}`
	journal := &GuildEnforcementJournal{}
	if err := json.Unmarshal([]byte(old), journal); err != nil {
		t.Fatal(err)
	}
	if journal.GuildIDs != nil {
		t.Fatalf("control: the old journal has guild_ids %v", journal.GuildIDs)
	}

	data, err := json.Marshal(journal)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		GuildIDs []string `json:"guild_ids"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	slices.Sort(saved.GuildIDs)
	if want := []string{"g1", "g2", "g3"}; !slices.Equal(saved.GuildIDs, want) {
		t.Errorf("guild_ids = %v, want %v", saved.GuildIDs, want)
	}
}
