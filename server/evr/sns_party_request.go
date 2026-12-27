package evr

import (
	"encoding/binary"
	"fmt"
)

// SNSPartyRequestNotify is our own message, not one of the game's: a friend asks to join the receiver
// in a party. EVR-Runtime takes it before the game does and reads the requests with the
// party/requests RPC; it is sent only to clients of social level >= 1.
type SNSPartyRequestNotify struct {
	Header    uint64
	AccountID uint64 // who asks
}

func (m SNSPartyRequestNotify) Token() string   { return "SNSPartyRequestNotify" }
func (m *SNSPartyRequestNotify) Symbol() Symbol { return ToSymbol(m.Token()) }

func (m *SNSPartyRequestNotify) Stream(s *EasyStream) error {
	return RunErrorFunctions([]func() error{
		func() error { return s.StreamNumber(binary.LittleEndian, &m.Header) },
		func() error { return s.StreamNumber(binary.LittleEndian, &m.AccountID) },
	})
}

func (m SNSPartyRequestNotify) String() string {
	return fmt.Sprintf("SNSPartyRequestNotify(account=%d)", m.AccountID)
}
