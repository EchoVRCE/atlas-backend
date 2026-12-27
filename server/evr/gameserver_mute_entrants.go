package evr

import (
	"fmt"

	"github.com/gofrs/uuid/v5"
)

// GameServerMuteEntrants tells a game server to mute (or unmute) entrants' voice chat. It is sent
// only to servers that register the "server_mute" feature (the Rust server); a stock server would
// not know the symbol.
// NOTE: This is an unofficial message created for Atlas. The payload is null-terminated JSON.
type GameServerMuteEntrants struct {
	EntrantIDs []uuid.UUID `json:"entrant_ids"`
	Muted      bool        `json:"muted"`
}

func NewGameServerMuteEntrants(muted bool, entrantIDs ...uuid.UUID) *GameServerMuteEntrants {
	return &GameServerMuteEntrants{EntrantIDs: entrantIDs, Muted: muted}
}

func (m GameServerMuteEntrants) Token() string {
	return "ERGameServerMuteEntrants"
}

func (m *GameServerMuteEntrants) Symbol() Symbol {
	return Symbol(0x7777777777770C00)
}

func (m *GameServerMuteEntrants) Stream(s *EasyStream) error {
	return s.StreamJson(m, true, NoCompression)
}

func (m *GameServerMuteEntrants) String() string {
	return fmt.Sprintf("GameServerMuteEntrants(muted=%t, entrants=%v)", m.Muted, m.EntrantIDs)
}
