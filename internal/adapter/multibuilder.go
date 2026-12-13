package adapter

import (
	"fmt"
	"time"

	"github.com/open-ships/n2k/internal/decoder"
	"github.com/open-ships/n2k/internal/framer"
	"github.com/open-ships/n2k/raw"
)

const (
	defaultFastPacketTTL      = 2 * time.Second
	defaultMaxFastPacketState = 2048
)

// MultiBuilder assembles fast packets independently for each capture source,
// network, connection and claim lifetime. Its owner serializes Add calls.
type MultiBuilder struct {
	sequences map[fastPacketKey]*sequence
	now       func() time.Time
	ttl       time.Duration
	nextSweep time.Time
	maxActive int
}

type fastPacketKey struct {
	adapter, network            string
	connectionEpoch, claimEpoch uint64
	source, destination         uint8
	direction                   raw.Direction
	pgn                         uint32
	seqID                       uint8
}

func NewMultiBuilder() *MultiBuilder {
	return &MultiBuilder{
		sequences: make(map[fastPacketKey]*sequence),
		now:       time.Now,
		ttl:       defaultFastPacketTTL,
		maxActive: defaultMaxFastPacketState,
	}
}

func keyForPacket(p *decoder.Packet) fastPacketKey {
	destination := uint8(framer.BroadcastAddr)
	if p.Info.TargetId != nil {
		destination = *p.Info.TargetId
	}
	return fastPacketKey{
		adapter: p.Info.AdapterID, network: p.Info.NetworkID,
		connectionEpoch: p.Info.ConnectionEpoch, claimEpoch: p.Info.ClaimEpoch,
		source: p.Info.SourceId, destination: destination, direction: p.Info.Direction,
		pgn: p.Info.PGN, seqID: p.SeqId,
	}
}

// Add borrows one frame. On completion the packet takes ownership of the
// assembled payload and the metadata captured with frame zero.
func (m *MultiBuilder) Add(p *decoder.Packet) {
	if p == nil {
		return
	}
	p.Complete = false
	if len(p.Data) == 0 {
		p.ParseErrors = append(p.ParseErrors, fmt.Errorf("fast-packet frame has no header byte"))
		return
	}
	p.GetSeqFrame()
	key := keyForPacket(p)
	now := m.now()
	if !now.Before(m.nextSweep) {
		m.evictExpired(now)
		m.nextSweep = now.Add(m.ttl)
	}
	seq := m.sequences[key]
	if len(p.Data) > 8 {
		delete(m.sequences, key)
		p.ParseErrors = append(p.ParseErrors, fmt.Errorf("fast-packet frame exceeds 8 bytes"))
		return
	}
	if p.FrameNum == 0 {
		// A second start always replaces the earlier transfer and both clocks.
		delete(m.sequences, key)
		var err error
		seq, err = startSequence(p, now)
		if err != nil {
			p.ParseErrors = append(p.ParseErrors, err)
			return
		}
		if seq.missing != 0 {
			m.evictOldestIfFull()
			m.sequences[key] = seq
			return
		}
	} else {
		if seq == nil {
			return
		}
		// A replay can advance capture time much faster than the wall clock.
		// Compare capture clocks only within this exact source and epoch.
		if now.Sub(seq.updated) >= m.ttl || (!seq.captured.IsZero() && !p.Info.Timestamp.IsZero() && p.Info.Timestamp.Sub(seq.captured) >= m.ttl) {
			delete(m.sequences, key)
			return
		}
		if err := seq.add(p, now); err != nil {
			delete(m.sequences, key)
			p.ParseErrors = append(p.ParseErrors, err)
			return
		}
		if seq.missing != 0 {
			return
		}
		delete(m.sequences, key)
	}
	p.Info, p.Data, p.Complete = seq.info, seq.data, true
}

func (m *MultiBuilder) evictExpired(now time.Time) {
	for key, seq := range m.sequences {
		if now.Sub(seq.updated) >= m.ttl {
			delete(m.sequences, key)
		}
	}
}

func (m *MultiBuilder) evictOldestIfFull() {
	if len(m.sequences) < m.maxActive {
		return
	}
	var oldest *sequence
	var oldestKey fastPacketKey
	for key, seq := range m.sequences {
		if oldest == nil || seq.updated.Before(oldest.updated) {
			oldest, oldestKey = seq, key
		}
	}
	delete(m.sequences, oldestKey)
}
