package evr

import (
	"fmt"

	"github.com/gofrs/uuid/v5"
)

// GameServerResumeMatch is what a game server says, before it registers, when it still hosts a match that began before it
// lost its connection: who is in it now. It is sent only after Atlas said that it can (GameServerResumeMatchResult with Ready).
// NOTE: This is an unofficial message created for Atlas. The payload is null-terminated JSON.
type GameServerResumeMatch struct {
	LobbyID    uuid.UUID   `json:"lobby_id"`
	EntrantIDs []uuid.UUID `json:"entrant_ids"`
}

func (m GameServerResumeMatch) Token() string {
	return "ERGameServerResumeMatch"
}

func (m *GameServerResumeMatch) Symbol() Symbol {
	return Symbol(0x7777777777770D00)
}

func (m *GameServerResumeMatch) Stream(s *EasyStream) error {
	return s.StreamJson(m, true, NoCompression)
}

func (m *GameServerResumeMatch) String() string {
	return fmt.Sprintf("GameServerResumeMatch(lobby_id=%s, entrants=%v)", m.LobbyID, m.EntrantIDs)
}

// GameServerResumeMatchResult answers GameServerResumeMatch. OK: the server registers next, and gets its match back with
// the registration. Retry: not yet, but the same question may be answered otherwise in a while. Ready is not an answer: it
// is what a server that connects with resume=1 hears first, and says that it may ask.
type GameServerResumeMatchResult struct {
	Ready  bool   `json:"ready,omitempty"`
	OK     bool   `json:"ok"`
	Retry  bool   `json:"retry"`
	Reason string `json:"reason,omitempty"`
}

func (m GameServerResumeMatchResult) Token() string {
	return "ERGameServerResumeMatchResult"
}

func (m *GameServerResumeMatchResult) Symbol() Symbol {
	return Symbol(0x7777777777770E00)
}

func (m *GameServerResumeMatchResult) Stream(s *EasyStream) error {
	return s.StreamJson(m, true, NoCompression)
}

func (m *GameServerResumeMatchResult) String() string {
	return fmt.Sprintf("GameServerResumeMatchResult(ready=%t, ok=%t, retry=%t, reason=%s)", m.Ready, m.OK, m.Retry, m.Reason)
}
