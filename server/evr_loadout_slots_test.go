package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// fullTestLoadout sets every one of the 22 loadout slots, each (where the game has one) to an item
// other than the slot's default, so a slot that is dropped or reset anywhere on the way shows.
func fullTestLoadout() evr.CosmeticLoadout {
	return evr.CosmeticLoadout{
		Banner:         "rwd_banner_0001",
		Booster:        "rwd_booster_arcade_s1_a",
		Bracer:         "rwd_bracer_arcade_s1_a",
		Chassis:        "rwd_chassis_automaton_s2_a",
		Decal:          "decal_bear_paw_a",
		DecalBody:      "decal_alien_head_a",
		DecalBorder:    "rwd_decalborder_default",
		DecalBack:      "rwd_decalback_default",
		Emissive:       "emissive_default",
		Emote:          "emote_angry_face_a",
		GoalFX:         "rwd_goal_fx_0002",
		Medal:          "rwd_medal_0001",
		Pattern:        "pattern_angles_a",
		PatternBody:    "pattern_arrowheads_a",
		PIP:            "rwd_pip_0001",
		SecondEmote:    "emote_bats_a",
		Tag:            "rwd_tag_0016",
		Tint:           "tint_neutral_b_default",
		TintAlignmentA: "tint_blue_b_default",
		TintAlignmentB: "tint_orange_b_default",
		TintBody:       "tint_neutral_c_default",
		Title:          "rwd_title_0003",
	}
}

// ownAll is a wallet granting every item of the loadout.
func ownAll(l evr.CosmeticLoadout) string {
	parts := []string{}
	for _, item := range l.ToMap() {
		if item != "" {
			parts = append(parts, fmt.Sprintf(`"cosmetic:arena:%s":1`, item))
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func requireLoadout(t *testing.T, want, got evr.CosmeticLoadout) {
	t.Helper()
	w, g := want.ToMap(), got.ToMap()
	for slot := range w {
		if w[slot] != g[slot] {
			t.Errorf("slot %s = %q, want %q", slot, g[slot], w[slot])
		}
	}
}

// Every slot of the loadout resolves from its symbol, including decalborder and decalback, whose
// symbols are not in the global symbol table and so came back as hex from Symbol.String.
func TestLoadoutSlotNameResolvesEverySlot(t *testing.T) {
	slots := evr.CosmeticLoadout{}.ToMap()
	if len(slots) != 22 {
		t.Fatalf("the loadout has %d slots, want 22", len(slots))
	}
	for name := range slots {
		got, ok := loadoutSlotName(evr.ToSymbol(name))
		if !ok || got != name {
			t.Errorf("slot %s resolved to %q, %v", name, got, ok)
		}
		var l evr.CosmeticLoadout
		if !setLoadoutSlot(&l, name, "x") {
			t.Errorf("setLoadoutSlot does not know slot %s", name)
		}
	}
	for _, name := range []string{"decalborder", "decalback"} {
		if s := evr.ToSymbol(name).String(); s == name {
			t.Logf("%s is now in the symbol table; loadoutSlotName no longer depends on that", name)
		}
	}
	if _, ok := loadoutSlotName(evr.ToSymbol("not_a_slot")); ok {
		t.Fatal("an unknown slot resolved")
	}
}

// legacyLoadoutJSON is a GameServerSaveLoadoutRequest payload naming every slot of l (or only the
// slot `only`, if set), as an Echo-RS or legacy-protocol server sends it (slot and item as hex symbols).
func legacyLoadoutJSON(t *testing.T, l evr.CosmeticLoadout, only string, number int) []byte {
	t.Helper()
	items := map[string]string{}
	for slot, item := range l.ToMap() {
		if only != "" && slot != only {
			continue
		}
		items[fmt.Sprintf("0x%016x", uint64(evr.ToSymbol(slot)))] = fmt.Sprintf("0x%016x", uint64(evr.ToSymbol(item)))
	}
	b, err := json.Marshal(GameServerLoadoutPayload{Number: number, LoadoutInstances: []GameServerLoadoutInstance{{InstanceName: "0x0", Items: items}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A server's save of a full loadout keeps all 22 slots through storage (what the next login reads),
// on the legacy JSON path (Echo-RS) and the protobuf path (nevr servers). A later save naming one
// slot changes only that slot.
func TestGameServerSaveLoadoutKeepsEverySlot(t *testing.T) {
	want := fullTestLoadout()
	for _, path := range []string{"legacy", "proto"} {
		t.Run(path, func(t *testing.T) {
			f := newProtoLoadoutFixture(t)
			f.nk.account.Wallet = ownAll(want)
			f.profile.account = f.nk.account
			seedProtoLoadoutProfile(t, f.nk, f.entrantUser, f.profile)
			ctx := context.Background()

			save := func(l evr.CosmeticLoadout, only string) {
				t.Helper()
				if path == "legacy" {
					raw := legacyLoadoutJSON(t, l, only, 7)
					req := &evr.GameServerSaveLoadoutRequest{EntrantSessionID: f.entrantID, Loadout: raw}
					if err := applyGameServerSaveLoadoutLegacy(ctx, zap.NewNop(), f.nk, nil, f.senderID, req); err != nil {
						t.Fatal(err)
					}
					return
				}
				items := []*rtapi.LoadoutItem{}
				for slot, item := range l.ToMap() {
					if only != "" && slot != only {
						continue
					}
					items = append(items, &rtapi.LoadoutItem{SlotType: uint64(evr.ToSymbol(slot)), EquippedItem: uint64(evr.ToSymbol(item))})
				}
				f.msg.LoadoutInstances = []*rtapi.LoadoutInstance{{Items: items}}
				if err := applyGameServerSaveLoadoutProto(ctx, zap.NewNop(), f.nk, nil, f.senderID, f.msg); err != nil {
					t.Fatal(err)
				}
			}

			save(want, "")
			requireLoadout(t, want, loadProtoLoadoutProfile(t, f.nk, f.entrantUser).LoadoutCosmetics.Loadout)

			changed := want
			changed.SecondEmote = "emote_angry_face_a"
			save(changed, "secondemote")
			requireLoadout(t, changed, loadProtoLoadoutProfile(t, f.nk, f.entrantUser).LoadoutCosmetics.Loadout)

			// What the next login serves: the stored loadout, sanitized against the wallet.
			served, _, err := equippedCosmeticsForProfile(loadProtoLoadoutProfile(t, f.nk, f.entrantUser), nil)
			if err != nil {
				t.Fatal(err)
			}
			requireLoadout(t, changed, served)
		})
	}
}

// The newly reachable slots keep atlas's rule: an item the player does not own is stripped. A
// decalborder (whose default is no item) is cleared rather than kept.
func TestGameServerSaveLoadoutStripsUnownedFromNewlyReachableSlots(t *testing.T) {
	f := newProtoLoadoutFixture(t)
	unowned := evr.ToSymbol("rwd_decalborder_test_unowned")
	f.msg.LoadoutInstances = []*rtapi.LoadoutInstance{{Items: []*rtapi.LoadoutItem{
		{SlotType: uint64(evr.ToSymbol("decalborder")), EquippedItem: uint64(unowned)},
	}}}
	if err := applyGameServerSaveLoadoutProto(context.Background(), zap.NewNop(), f.nk, nil, f.senderID, f.msg); err != nil {
		t.Fatal(err)
	}
	got := loadProtoLoadoutProfile(t, f.nk, f.entrantUser).LoadoutCosmetics.Loadout
	if got.DecalBorder != "" {
		t.Fatalf("unowned decalborder kept as %q", got.DecalBorder)
	}
	requireLoadout(t, evr.DefaultCosmeticLoadout(), got)
}

// The stock server path (the client's item_equipped remote log) now saves a decal border; it used to
// fail as an unknown category.
func TestLoadoutEquipItem_DecalBorder(t *testing.T) {
	msg := evr.RemoteLogCustomizationMetricsPayload{ItemName: "rwd_decalborder_default"}
	category, name, err := msg.GetEquippedCustomization()
	if err != nil {
		t.Fatal(err)
	}
	base := fullTestLoadout()
	base.DecalBorder = ""
	got, err := LoadoutEquipItem(base, category, name)
	if err != nil {
		t.Fatalf("equip: %v", err)
	}
	want := base
	want.DecalBorder = "rwd_decalborder_default"
	requireLoadout(t, want, got)
}

// On the stock server path, an equip of one slot leaves every slot it does not couple alone. The
// couplings are the remote log's limit: it names the item, never the slot, so an emote fills both
// emote slots, and a decal, pattern or tint fills both of its slots.
func TestLoadoutEquipItem_TouchesOnlyItsSlots(t *testing.T) {
	cases := map[string][]string{
		"rwd_chassis_anubis_s2_a": {"chassis"},
		"rwd_booster_anubis_s2_a": {"booster"},
		"rwd_bracer_anubis_s2_a":  {"bracer"},
		"rwd_banner_0002":         {"banner"},
		"rwd_medal_0002":          {"medal"},
		"rwd_goal_fx_0003":        {"goal_fx"},
		"rwd_title_0016":          {"title"},
		"rwd_tag_0017":            {"tag"},
		"rwd_pip_0005":            {"pip"},
		"rwd_decalborder_default": {"decalborder"},
		"emote_broken_heart_a":    {"emote", "secondemote"},
		"decal_bomb_a":            {"decal", "decal_body"},
		"pattern_bananas_a":       {"pattern", "pattern_body"},
		"tint_neutral_a_default":  {"tint", "tint_body"},
	}
	for item, slots := range cases {
		base := fullTestLoadout()
		base.DecalBorder = ""
		msg := evr.RemoteLogCustomizationMetricsPayload{ItemName: item}
		category, name, _ := msg.GetEquippedCustomization()
		got, err := LoadoutEquipItem(base, category, name)
		if err != nil {
			t.Errorf("%s: %v", item, err)
			continue
		}
		want := base.ToMap()
		for _, s := range slots {
			want[s] = item
		}
		var w evr.CosmeticLoadout
		w.FromMap(want)
		requireLoadout(t, w, got)
	}
}

func TestGameServerSavesLoadouts(t *testing.T) {
	cases := []struct {
		label *MatchLabel
		want  bool
	}{
		{nil, false},
		{&MatchLabel{}, false},
		{&MatchLabel{GameServer: &GameServerPresence{}}, false},                                       // stock server
		{&MatchLabel{GameServer: &GameServerPresence{Features: []string{"other"}}}, false},            // stock server
		{&MatchLabel{GameServer: &GameServerPresence{NativeSupport: true}}, true},                     // nevr
		{&MatchLabel{GameServer: &GameServerPresence{Features: []string{"save_loadout"}}}, true},      // Echo-RS
		{&MatchLabel{GameServer: &GameServerPresence{Features: []string{"a", "save_loadout"}}}, true}, // Echo-RS
	}
	for i, c := range cases {
		if got := gameServerSavesLoadouts(c.label); got != c.want {
			t.Errorf("case %d: %v, want %v", i, got, c.want)
		}
	}
}

// labelNK serves one match label for MatchGet.
type labelNK struct {
	*protoLoadoutNK
	matchID MatchID
	label   *MatchLabel
}

func (m *labelNK) MatchGet(ctx context.Context, id string) (*api.Match, error) {
	if id != m.matchID.String() {
		return nil, nil
	}
	b, _ := json.Marshal(m.label)
	return &api.Match{MatchId: id, Label: wrapperspb.String(string(b))}, nil
}

// paramsSession is a session with parameters, as the session registry holds it.
func paramsSession(params *SessionParameters) *sessionWS {
	return &sessionWS{id: uuid.Must(uuid.NewV4()), ctx: context.WithValue(context.Background(), ctxSessionParametersKey{}, atomic.NewPointer(params))}
}

// The skip of the remote-log equip finds the match through the sender's lobby session: the client
// sends remote logs on its login connection and plays on its lobby connection. Before, it looked only
// at the login session, found no match, and applied the lossy equip on top of the server's exact save.
func TestRemoteLogEquipSavedByServerFindsTheLobbySessionsMatch(t *testing.T) {
	f := newProtoLoadoutFixture(t) // the entrant's lobby session (entrantSID) is in f.matchID
	params := &SessionParameters{}
	login := paramsSession(params)
	lobby := &sessionWS{id: f.entrantSID, ctx: login.ctx}
	params.lobbySession = lobby
	registry := &sessionMapRegistry{sessions: map[uuid.UUID]Session{login.id: login, lobby.id: lobby}}

	if ids := remoteLogPlaySessionIDs(registry, login.id); len(ids) != 2 || ids[1] != f.entrantSID {
		t.Fatalf("play sessions = %v, want the login session then its lobby session", ids)
	}
	if ids := remoteLogPlaySessionIDs(registry, lobby.id); len(ids) != 1 {
		t.Fatalf("a lobby session's own play sessions = %v, want itself only", ids)
	}
	if ids := remoteLogPlaySessionIDs(nil, login.id); len(ids) != 1 {
		t.Fatalf("no registry: %v", ids)
	}

	ctx := context.Background()
	for _, c := range []struct {
		name  string
		label *MatchLabel
		want  bool
	}{
		{"echo-rs", &MatchLabel{GameServer: &GameServerPresence{Features: []string{GameServerFeatureSaveLoadout}}}, true},
		{"nevr", &MatchLabel{GameServer: &GameServerPresence{NativeSupport: true}}, true},
		{"stock", &MatchLabel{GameServer: &GameServerPresence{}}, false},
	} {
		nk := &labelNK{protoLoadoutNK: f.nk, matchID: f.matchID, label: c.label}
		if got := remoteLogEquipSavedByServer(ctx, nk, registry, login.id); got != c.want {
			t.Errorf("%s via the login session: %v, want %v", c.name, got, c.want)
		}
		if got := remoteLogEquipSavedByServer(ctx, nk, registry, lobby.id); got != c.want {
			t.Errorf("%s via the lobby session: %v, want %v", c.name, got, c.want)
		}
	}
	// A login session with no lobby session and no match: the equip applies.
	alone := paramsSession(&SessionParameters{})
	registry.sessions[alone.id] = alone
	if remoteLogEquipSavedByServer(ctx, &labelNK{protoLoadoutNK: f.nk, matchID: f.matchID, label: &MatchLabel{GameServer: &GameServerPresence{NativeSupport: true}}}, registry, alone.id) {
		t.Fatal("a session in no match was treated as on a saving server")
	}
}

// An owned item the hash table does not know (a release model, an asset-site cosmetic) is saved by its name, not
// stripped: the server sends only its hash.
func TestGameServerSaveLoadoutKeepsOwnedItemsTheTableDoesNotKnow(t *testing.T) {
	const jack = "rwd_chassis_le1_jack_a"
	if _, known := evr.SymbolCache[evr.ToSymbol(jack)]; known {
		t.Fatalf("%s is in the hash table; the test needs a name it does not know", jack)
	}
	f := newProtoLoadoutFixture(t)
	want := evr.DefaultCosmeticLoadout()
	want.Chassis = jack
	f.nk.account.Wallet = ownAll(want)
	f.profile.account = f.nk.account
	seedProtoLoadoutProfile(t, f.nk, f.entrantUser, f.profile)
	f.msg.LoadoutInstances = []*rtapi.LoadoutInstance{{Items: []*rtapi.LoadoutItem{
		{SlotType: uint64(evr.ToSymbol("chassis")), EquippedItem: uint64(evr.ToSymbol(jack))},
	}}}
	if err := applyGameServerSaveLoadoutProto(context.Background(), zap.NewNop(), f.nk, nil, f.senderID, f.msg); err != nil {
		t.Fatal(err)
	}
	if got := loadProtoLoadoutProfile(t, f.nk, f.entrantUser).LoadoutCosmetics.Loadout.Chassis; got != jack {
		t.Fatalf("chassis saved as %q, want %q", got, jack)
	}
}
