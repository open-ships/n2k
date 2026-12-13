package adapter

import (
	"fmt"
	"time"

	"github.com/open-ships/n2k/internal/decoder"
	"github.com/open-ships/n2k/pgn"
)

// Frame zero carries six payload bytes. Each of the 31 possible continuation
// frames carries seven, for a maximum of 223 bytes.
const MaxFrameNum = 31

// A sequence owns one payload buffer. Continuations can arrive in any order
// after frame zero. Each bit of missing identifies an outstanding frame.
type sequence struct {
	info     pgn.MessageInfo
	data     []byte
	missing  uint32
	updated  time.Time
	captured time.Time
}

func startSequence(p *decoder.Packet, now time.Time) (*sequence, error) {
	if len(p.Data) < 2 {
		return nil, fmt.Errorf("fast-packet frame zero is shorter than 2 bytes")
	}
	size := int(p.Data[1])
	if size == 0 || size > 6+7*MaxFrameNum {
		return nil, fmt.Errorf("invalid fast-packet payload length %d", size)
	}
	if len(p.Data)-2 < min(6, size) {
		return nil, fmt.Errorf("short fast-packet frame zero for payload length %d", size)
	}
	// ceil((size-6)/7) continuations. Shift a mask of bits 1..31 so
	// frame zero is never marked missing, even for a full 32-frame packet.
	continuations := size / 7
	seq := &sequence{
		info: p.Info.Clone(), data: make([]byte, size),
		missing: (uint32(1)<<continuations - 1) << 1,
		updated: now, captured: p.Info.Timestamp,
	}
	copy(seq.data, p.Data[2:])
	return seq, nil
}

func (s *sequence) add(p *decoder.Packet, now time.Time) error {
	bit := uint32(1) << p.FrameNum
	if s.missing&bit == 0 {
		return fmt.Errorf("duplicate or unexpected fast-packet frame %d", p.FrameNum)
	}
	offset := 6 + 7*(int(p.FrameNum)-1)
	size := min(7, len(s.data)-offset)
	if len(p.Data)-1 < size {
		return fmt.Errorf("fast-packet frame %d has %d data bytes, expected %d", p.FrameNum, len(p.Data)-1, size)
	}
	copy(s.data[offset:offset+size], p.Data[1:])
	s.missing &^= bit
	s.updated = now
	if p.Info.Timestamp.After(s.captured) {
		s.captured = p.Info.Timestamp
	}
	return nil
}
