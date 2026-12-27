package server

import (
	"context"
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
)

// Equipping anything other than a decal leaves the body decal alone. It used
// to be reset to rwd_decalback_default on every equip.
func TestLoadoutEquipItem_KeepsDecalBody(t *testing.T) {
	loadout := evr.DefaultCosmeticLoadout()
	loadout.DecalBody = "decal_bomb_a"

	got, err := LoadoutEquipItem(loadout, "chassis", "rwd_chassis_body_s11_a")
	if err != nil {
		t.Fatalf("equip: %v", err)
	}
	if got.DecalBody != "decal_bomb_a" {
		t.Fatalf("decal_body = %q, want it kept", got.DecalBody)
	}

	got, err = LoadoutEquipItem(loadout, "decal", "decal_bomb_b")
	if err != nil {
		t.Fatalf("equip decal: %v", err)
	}
	if got.Decal != "decal_bomb_b" || got.DecalBody != "decal_bomb_b" {
		t.Fatalf("decal equip set decal=%q decal_body=%q", got.Decal, got.DecalBody)
	}
}

// A private match's server profile update is not an error: private matches
// simply do not count toward the boards.
func TestEventServerProfileUpdate_PrivateModesAreSkipped(t *testing.T) {
	for _, mode := range []evr.Symbol{evr.ModeArenaPrivate, evr.ModeCombatPrivate} {
		e := &EventServerProfileUpdate{Mode: mode, Update: evr.ServerProfileUpdate{Statistics: &evr.ServerProfileUpdateStatistics{}}}
		if err := e.Process(context.Background(), nil, &EventDispatcher{}); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

// An arena update with no arena stats is refused, not written as nothing.
func TestEventServerProfileUpdate_ArenaNeedsArenaStats(t *testing.T) {
	e := &EventServerProfileUpdate{Mode: evr.ModeArenaPublic, Update: evr.ServerProfileUpdate{Statistics: &evr.ServerProfileUpdateStatistics{}}}
	if err := e.Process(context.Background(), nil, &EventDispatcher{}); err == nil {
		t.Fatal("want an error for an arena update without arena stats")
	}
}
