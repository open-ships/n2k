package n2k

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/internal/adapter"
	"github.com/open-ships/n2k/internal/decoder"
	"github.com/open-ships/n2k/internal/transport"
	"github.com/open-ships/n2k/pgn"
	"github.com/open-ships/n2k/raw"
)

// infoCarrier is a local interface for types that expose MessageInfo through
// a typed method (eliminating the need for reflection). Both pgn.PGN and
// pgn.UnknownPGN satisfy this interface.
type infoCarrier interface {
	MessageInfo() pgn.MessageInfo
}

// readPipeline is the single decode path shared by Scanner, Receive, and
// Client: raw CAN frame -> passive ISO assembly (standalone readers) ->
// pre-filter -> fast-packet assembly -> decode ->
// unknown-PGN policy -> post-filter -> out channel.
type readPipeline struct {
	mu              sync.Mutex
	managedEpoch    bool
	connectionEpoch uint64
	claimEpoch      uint64
	ctx             context.Context
	log             *slog.Logger
	includeUnknown  bool
	filter          *filter
	adapter         *adapter.CANAdapter
	decoder         *decoder.Decoder
	passiveTP       *transport.PassiveReceiver
	emit            func(pgn.Message)
	observe         func(raw.Observation)
}

// newReadPipeline reuses the client's filter or compiles one for a standalone
// reader. The source owner manages the lifetime of the output.
func newReadPipeline(ctx context.Context, cfg config, emit func(pgn.Message)) (*readPipeline, error) {
	log := cfg.logger
	if log == nil {
		log = slog.Default()
	}
	if err := cfg.prepareFilter(); err != nil {
		return nil, err
	}
	p := &readPipeline{
		ctx:            ctx,
		log:            log,
		includeUnknown: cfg.includeUnknown,
		filter:         cfg.compiledFilter,
		adapter:        adapter.NewCANAdapter(),
		decoder:        decoder.New(),
		passiveTP:      transport.NewPassiveReceiver(),
		emit:           emit,
	}
	p.decoder.SetOutput(p)
	p.adapter.SetOutput(p)
	return p, nil
}

// HandleFrame is the single entry point for raw CAN frames (pre-filter + assembly + decode).
func (p *readPipeline) HandleFrame(frame can.Frame) {
	now := time.Now()
	p.HandleObservation(raw.Observation{
		Kind:       raw.KindFrame,
		Timestamp:  now,
		ReceivedAt: now,
		Direction:  raw.DirectionReceived,
		Frame:      &frame,
	})
}

// HandleObservation is the source-aware pipeline entry point.
func (p *readPipeline) HandleObservation(observation raw.Observation) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.acceptEpoch(observation.ConnectionEpoch, observation.ClaimEpoch) {
		return
	}
	observation = normalizeObservation(observation)
	if observation.Kind == raw.KindMessage {
		info := messageInfoForObservation(observation)
		if p.filter != nil && !p.filter.evalPre(info) {
			return
		}
		packet := decoder.NewPacket(info, observation.Payload)
		packet.Complete = true
		p.decoder.Decode(packet)
		return
	}
	if observation.Kind != raw.KindFrame || observation.Frame == nil {
		return
	}
	info := messageInfoForObservation(observation)
	// A live Client owns active ISO transport separately. Standalone readers
	// assemble before filtering so filters can name the transported PGN.
	if !p.managedEpoch {
		assembledInfo, payload, err := p.passiveTP.Handle(*observation.Frame, info)
		if err != nil {
			p.log.Warn("discarding passive ISO transport", "error", err)
		}
		if payload != nil {
			p.decodeAssembled(assembledInfo, payload)
		}
	}
	if p.filter != nil {
		if !p.filter.evalPre(info) {
			return
		}
	}
	p.adapter.HandleMessageWithInfo(observation.Frame, info)
}

// Decode exposes the assembled payload before typed decoding.
func (p *readPipeline) Decode(packet decoder.Packet) {
	if p.observe != nil {
		p.observe(observationFromPacket(raw.KindMessage, packet, ""))
	}
	p.decoder.Decode(packet)
}

// The sink borrows the observation for the duration of the call. The live
// hub and system router each clone at their subscriber boundary.
func (p *readPipeline) setObservationOutput(observe func(raw.Observation)) {
	p.observe = observe
}

// InjectAssembled feeds an already-assembled payload (e.g. an ISO-TP reassembly)
// through variant selection and decode. Replaces the decoder-internals knowledge
// that previously lived in Client's transport OnComplete closure.
func (p *readPipeline) InjectAssembled(info pgn.MessageInfo, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.acceptEpoch(info.ConnectionEpoch, info.ClaimEpoch) {
		return
	}
	p.decodeAssembled(info, data)
}

// deliverCompletedTransfer receives a transfer already admitted in its original
// epoch. The command itself can change our address before user delivery. Keep
// that observation's original identity without reopening partial assemblies.
func (p *readPipeline) deliverCompletedTransfer(info pgn.MessageInfo, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decodeAssembled(info, data)
}

func (p *readPipeline) decodeAssembled(info pgn.MessageInfo, data []byte) {
	if p.filter != nil && !p.filter.evalPre(info) {
		return
	}
	packet := decoder.NewPacket(info, data)
	packet.Complete = true
	p.Decode(packet)
}

// resetEpoch enables Client-owned lifecycle ordering and discards partial fast
// packets before accepting a new network session. Standalone scanners never
// call this: their sources may contain independent or historical epochs.
func (p *readPipeline) resetEpoch(connection, claim uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.managedEpoch = true
	p.acceptEpoch(connection, claim)
}

func (p *readPipeline) acceptEpoch(connection, claim uint64) bool {
	if !p.managedEpoch {
		return true
	}
	if connection < p.connectionEpoch || claim < p.claimEpoch {
		return false
	}
	if connection != p.connectionEpoch || claim != p.claimEpoch {
		p.connectionEpoch, p.claimEpoch = connection, claim
		p.adapter = adapter.NewCANAdapter()
		p.adapter.SetOutput(p)
	}
	return true
}

// HandleStruct implements decoder.Handler: unknown-PGN policy, post-filter,
// and delivery.
func (p *readPipeline) HandleStruct(msg pgn.Message) {
	if msg == nil {
		return
	}
	if u, ok := msg.(*pgn.UnknownPGN); ok {
		if p.observe != nil {
			reason := "unknown PGN"
			if u.Reason != nil {
				reason = u.Reason.Error()
			}
			p.observe(observationFromPacket(raw.KindDecodeError, decoder.Packet{Info: u.Info, Data: u.Data}, reason))
		}
		if !p.includeUnknown {
			p.log.Debug("dropping unknown PGN", "pgn", u.Info.PGN, "reason", u.Reason)
			return
		}
	}
	if p.filter != nil && p.filter.hasPost {
		carrier, ok := msg.(infoCarrier)
		if !ok {
			return
		}
		if !p.filter.evalPostWithInfo(carrier.MessageInfo(), structToFilterMap(msg)) {
			return
		}
	}
	if p.emit != nil && p.ctx.Err() == nil {
		p.emit(msg)
	}
}

func channelEmitter(ctx context.Context, out chan<- pgn.Message) func(pgn.Message) {
	return func(msg pgn.Message) {
		select {
		case out <- msg:
		case <-ctx.Done():
		}
	}
}
