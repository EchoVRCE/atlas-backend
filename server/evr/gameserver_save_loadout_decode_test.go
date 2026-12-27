package evr

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/gofrs/uuid/v5"
)

// TestParsePacket_GameServerSaveLoadoutRequest decodes a save framed the way the
// Rust game server writes it (EchoRustServer src/upstream.rs nakama_save_loadout):
// guid, platform u64, account u64, slot u32, null-terminated JSON. Before
// 0x7777777777770B00 was in SymbolTypes this returned ErrSymbolNotFound and the
// save was dropped.
func TestParsePacket_GameServerSaveLoadoutRequest(t *testing.T) {
	entrant := uuid.Must(uuid.NewV4())
	payload := bytes.Buffer{}

	var guid [16]byte
	{
		s := NewEasyStream(EncodeMode, nil)
		if err := s.StreamGUID(&entrant); err != nil {
			t.Fatal(err)
		}
		copy(guid[:], s.Bytes())
	}
	payload.Write(guid[:])
	_ = binary.Write(&payload, binary.LittleEndian, uint64(4))     // platform
	_ = binary.Write(&payload, binary.LittleEndian, uint64(12345)) // account
	_ = binary.Write(&payload, binary.LittleEndian, uint32(0))     // loadout slot
	payload.WriteString(`{"slot":0,"number":7,"loadout_instances":[]}`)
	payload.WriteByte(0)

	pkt := bytes.Buffer{}
	pkt.Write(MessageMarker)
	_ = binary.Write(&pkt, binary.LittleEndian, uint64(0x7777777777770B00))
	_ = binary.Write(&pkt, binary.LittleEndian, uint64(payload.Len()))
	pkt.Write(payload.Bytes())

	msgs, err := ParsePacket(pkt.Bytes())
	if err != nil {
		t.Fatalf("ParsePacket: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	m, ok := msgs[0].(*GameServerSaveLoadoutRequest)
	if !ok {
		t.Fatalf("got %T, want *GameServerSaveLoadoutRequest", msgs[0])
	}
	if m.EntrantSessionID != entrant {
		t.Errorf("entrant = %s, want %s", m.EntrantSessionID, entrant)
	}
	if m.EvrID.AccountId != 12345 {
		t.Errorf("account = %d, want 12345", m.EvrID.AccountId)
	}
	if !bytes.Contains(m.Loadout, []byte(`"loadout_instances"`)) {
		t.Errorf("loadout JSON = %q", m.Loadout)
	}
}

// TestSymbolTypes_CoversEveryCustomServerMessage: a type NewMessageFromHash can
// build but SymbolTypes lacks is never decoded off the wire. That is how
// 0x7777777777770B00 was dropped.
func TestSymbolTypes_CoversEveryCustomServerMessage(t *testing.T) {
	for sym := uint64(0x7777777777770000); sym <= 0x7777777777771F00; sym += 0x100 {
		if NewMessageFromHash(sym) == nil {
			continue
		}
		if _, ok := SymbolTypes[sym]; !ok {
			t.Errorf("0x%016X is built by NewMessageFromHash but missing from SymbolTypes, so ParsePacket drops it", sym)
		}
	}
}
