package server

import (
	"encoding/json"
	"testing"

	"github.com/gofrs/uuid/v5"
)

func TestInviteGuildsActiveFirstThenByName(t *testing.T) {
	active := uuid.Must(uuid.NewV4())
	out, err := inviteGuildsJSON([]inviteGuild{
		{ID: uuid.Must(uuid.NewV4()).String(), Name: "zeta"},
		{ID: active.String(), Name: "Main"},
		{ID: uuid.Must(uuid.NewV4()).String(), Name: "Alpha"},
	}, active)
	if err != nil {
		t.Fatal(err)
	}
	var got inviteGuildsResponse
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Active != active.String() || len(got.Guilds) != 3 {
		t.Fatalf("got %s", out)
	}
	if got.Guilds[0].Name != "Main" || got.Guilds[1].Name != "Alpha" || got.Guilds[2].Name != "zeta" {
		t.Fatalf("order: %s", out)
	}
}

func TestInviteGuildsActiveNotAMember(t *testing.T) {
	out, _ := inviteGuildsJSON([]inviteGuild{{ID: uuid.Must(uuid.NewV4()).String(), Name: "One"}}, uuid.Must(uuid.NewV4()))
	var got inviteGuildsResponse
	_ = json.Unmarshal([]byte(out), &got)
	if got.Active != "" || len(got.Guilds) != 1 {
		t.Fatalf("got %s", out)
	}
}

func TestInviteChosenGroupRefusesABadID(t *testing.T) {
	if _, err := inviteChosenGroup(nil, nil, "u", "not-a-uuid"); err == nil {
		t.Fatal("a bad group id was taken")
	}
	id := uuid.Must(uuid.NewV4())
	got, err := inviteChosenGroup(nil, nil, "u", id.String())
	if err != nil || got != id {
		t.Fatalf("got %v %v", got, err)
	}
}
