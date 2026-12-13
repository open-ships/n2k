package n2k

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"

	"github.com/open-ships/n2k/internal/framer"
	"github.com/open-ships/n2k/internal/transport"
	"github.com/open-ships/n2k/pgn"
)

// A write job retains only the wire header and an owned encoded payload.
// The source address comes from the client's validated claim at send time.
type messageSnapshot struct {
	number                uint32
	priority, destination uint8
	payload               []byte
}

func snapshotMessage(msg pgn.Message) (snapshot messageSnapshot, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("n2k: panic encoding message: %v", r)
		}
	}()
	if msg == nil {
		return snapshot, errors.New("n2k: cannot write a nil message")
	}
	value := reflect.ValueOf(msg)
	if value.Kind() == reflect.Pointer && value.IsNil() {
		return snapshot, fmt.Errorf("n2k: cannot write a nil %T", msg)
	}
	typed, ok := msg.(pgn.PGN)
	if !ok {
		return snapshot, fmt.Errorf("n2k: %T does not implement pgn.PGN", msg)
	}
	number := typed.PGNNumber()
	if number > 0x3FFFF {
		return snapshot, fmt.Errorf("n2k: PGN %d exceeds the 18-bit range", number)
	}
	if number&0x20000 != 0 {
		return snapshot, fmt.Errorf("n2k: PGN %d sets the reserved CAN-ID bit", number)
	}
	pduFormat := uint8(number >> 8)
	if pduFormat < 240 && number&0xff != 0 {
		return snapshot, fmt.Errorf("n2k: PDU1 PGN %d must have a zero group-extension byte", number)
	}
	info := typed.MessageInfo()
	priority, destination := uint8(6), uint8(framer.BroadcastAddr)
	if info.Priority != nil {
		priority = *info.Priority
	}
	if priority > 7 {
		return snapshot, fmt.Errorf("n2k: priority %d is outside 0-7", priority)
	}
	if info.TargetId != nil {
		destination = *info.TargetId
	}
	if destination != framer.BroadcastAddr && pduFormat >= 240 {
		return snapshot, fmt.Errorf("n2k: PDU2 PGN %d cannot target address %d", number, destination)
	}
	payload, err := typed.EncodePayload()
	if err != nil {
		return snapshot, fmt.Errorf("n2k: encode PGN %d: %w", number, err)
	}
	if len(payload) > transport.MaxPayloadBytes {
		return snapshot, fmt.Errorf("n2k: payload exceeds %d bytes", transport.MaxPayloadBytes)
	}
	// Custom encoders can return a slice backed by the caller's message.
	return messageSnapshot{number: number, priority: priority, destination: destination, payload: bytes.Clone(payload)}, nil
}
