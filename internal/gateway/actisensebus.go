package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/internal/actisense"
	"github.com/open-ships/n2k/raw"
)

const (
	actisenseCommandTimeout = 5 * time.Second
)

// ActisenseGatewayMetrics combines protocol-session counters across reconnect
// epochs with gateway lifecycle events.
type ActisenseGatewayMetrics struct {
	ConnectionEpochs uint64
	Reconnects       uint64
	GatewayResets    uint64
	Protocol         actisense.SessionMetrics
}

type actisenseConnection interface {
	io.Reader
	io.Writer
	io.Closer
}

// ActisenseConnection is the public package's byte-stream seam for a custom
// gateway transport. Close must promptly unblock Read and Write and may run
// concurrently with either operation.
type ActisenseConnection interface {
	io.Reader
	io.Writer
	io.Closer
}

// ActisenseOpen opens one connection epoch for a custom byte transport.
type ActisenseOpen func(context.Context) (ActisenseConnection, error)

type actisenseOpen func(context.Context) (actisenseConnection, error)

// ActisenseModeSetupError reports a failed acknowledged operating-mode setup.
// The public package translates it into ActisenseModeError.
type ActisenseModeSetupError struct {
	RequestedMode actisense.OperatingMode
	Err           error
}

func (e *ActisenseModeSetupError) Error() string {
	return fmt.Sprintf("actisense: acknowledged mode-%d setup failed: %v", e.RequestedMode, e.Err)
}

func (e *ActisenseModeSetupError) Unwrap() error { return e.Err }

type actisenseEpoch struct {
	number      uint64
	connection  actisenseConnection
	session     *actisense.Session
	priorMode   actisense.OperatingMode
	changedMode bool
	restoreOnce sync.Once
	mode        atomic.Uint32
}

// actisenseStreamBus owns reconnect, handshake, and request state for both TCP
// and serial Adapters. A fresh protocol Session is created for every epoch.
type actisenseStreamBus struct {
	log            *slog.Logger
	endpoint       string
	adapterID      string
	open           actisenseOpen
	reconnect      *ReconnectPolicy
	mode           actisense.OperatingMode
	rawCAN         bool
	preserveMode   bool
	commandTimeout time.Duration

	mu                 sync.Mutex
	epoch              *actisenseEpoch
	active             *actisenseEpoch // includes an opened, not-yet-ready connection
	closed             bool
	stopped            bool
	stopErr            error
	changed            chan struct{}
	done               chan struct{}
	acknowledgedEpochs uint64
	observer           func(bool, uint64)
	diagnosticObserver func(actisense.Diagnostic)
	wireObserver       func(actisense.WireDirection, time.Time, []byte)
	messageObserver    func(actisense.Message)
	modeObserver       func(actisense.OperatingMode)
	ready              chan struct{}
	readyOnce          sync.Once
	completedMetrics   actisense.SessionMetrics
	gatewayResets      uint64
}

func newActisenseStreamBus(log *slog.Logger, endpoint, adapterID string, open actisenseOpen, reconnect *ReconnectPolicy, mode actisense.OperatingMode, rawCAN bool) *actisenseStreamBus {
	if log == nil {
		log = slog.Default()
	}
	return &actisenseStreamBus{
		log:            log,
		endpoint:       endpoint,
		adapterID:      adapterID,
		open:           open,
		reconnect:      reconnect,
		mode:           mode,
		rawCAN:         rawCAN,
		commandTimeout: actisenseCommandTimeout,
		changed:        make(chan struct{}),
		done:           make(chan struct{}),
		ready:          make(chan struct{}),
	}
}

func newActisenseTCPStreamBus(log *slog.Logger, addr string, reconnect *ReconnectPolicy, mode actisense.OperatingMode, rawCAN bool) *actisenseStreamBus {
	open := func(ctx context.Context) (actisenseConnection, error) {
		var dialer net.Dialer
		connection, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("gateway: dialing %s: %w", addr, err)
		}
		return connection, nil
	}
	return newActisenseStreamBus(log, addr, "tcp:"+addr, open, reconnect, mode, rawCAN)
}

// RunActisenseTCPCapture negotiates a raw mode and preserves all observed
// datagrams, including those received while negotiating.
func RunActisenseTCPCapture(ctx context.Context, log *slog.Logger, address string, reconnect *ReconnectPolicy, mode actisense.OperatingMode, handler func(raw.Observation)) error {
	stream := newActisenseTCPStreamBus(log, address, reconnect, mode, false)
	defer func() { _ = stream.Close() }()
	return stream.RunObservations(ctx, handler)
}

func (b *actisenseStreamBus) Ready() <-chan struct{} { return b.ready }

func (b *actisenseStreamBus) SetConnectionObserver(observer func(bool, uint64)) {
	b.mu.Lock()
	b.observer = observer
	b.mu.Unlock()
}

func (b *actisenseStreamBus) SetDiagnosticObserver(observer func(actisense.Diagnostic)) {
	b.mu.Lock()
	b.diagnosticObserver = observer
	b.mu.Unlock()
}

func (b *actisenseStreamBus) SetWireObserver(observer func(actisense.WireDirection, time.Time, []byte)) {
	b.mu.Lock()
	b.wireObserver = observer
	b.mu.Unlock()
}

func (b *actisenseStreamBus) SetCommandTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("actisense: command timeout must be positive")
	}
	b.mu.Lock()
	b.commandTimeout = timeout
	b.mu.Unlock()
	return nil
}

func (b *actisenseStreamBus) Metrics() ActisenseGatewayMetrics {
	b.mu.Lock()
	epochs := b.acknowledgedEpochs
	resets := b.gatewayResets
	protocol := cloneActisenseSessionMetrics(b.completedMetrics)
	if b.epoch != nil {
		mergeActisenseSessionMetrics(&protocol, b.epoch.session.Metrics())
	}
	b.mu.Unlock()
	reconnects := uint64(0)
	if epochs > 1 {
		reconnects = epochs - 1
	}
	return ActisenseGatewayMetrics{ConnectionEpochs: epochs, Reconnects: reconnects, GatewayResets: resets, Protocol: protocol}
}

func (b *actisenseStreamBus) Run(ctx context.Context, handler func(can.Frame)) error {
	return b.RunObservations(ctx, func(observation raw.Observation) {
		if handler != nil && observation.Frame != nil {
			handler(*observation.Frame)
		}
	})
}

func (b *actisenseStreamBus) RunObservations(ctx context.Context, handler func(raw.Observation)) (runErr error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() { b.stop(runErr) }()
	go func() {
		select {
		case <-b.done:
			cancel()
		case <-runCtx.Done():
		}
	}()

	var backoff *Backoff
	if b.reconnect != nil {
		backoff = NewBackoff(*b.reconnect)
	}

	var connectionNumber uint64
	for {
		if err, done := b.exitError(ctx); done {
			return err
		}
		connection, err := b.open(runCtx)
		if err != nil {
			if exitErr, done := b.exitError(ctx); done {
				return exitErr
			}
			if backoff == nil {
				return err
			}
			b.log.Warn("actisense: opening Adapter failed, retrying", "endpoint", b.endpoint, "error", err)
			if !backoff.Wait(runCtx) {
				exitErr, _ := b.exitError(ctx)
				return exitErr
			}
			continue
		}

		connectionNumber++
		epochErr, connected := b.runEpoch(runCtx, connection, connectionNumber, handler)
		if connected && backoff != nil {
			backoff.Reset()
		}
		if exitErr, done := b.exitError(ctx); done {
			return exitErr
		}
		if backoff == nil {
			return epochErr
		}
		if epochErr != nil {
			b.log.Warn("actisense: connection lost, retrying", "endpoint", b.endpoint, "error", epochErr)
		} else {
			b.log.Info("actisense: connection closed, retrying", "endpoint", b.endpoint)
		}
		if !backoff.Wait(runCtx) {
			exitErr, _ := b.exitError(ctx)
			return exitErr
		}
	}
}

func (b *actisenseStreamBus) runEpoch(ctx context.Context, connection actisenseConnection, number uint64, handler func(raw.Observation)) (error, bool) {
	asciiLines := &actisenseCANASCIILines{}
	var published atomic.Bool
	handshakeFinished := make(chan struct{})
	epoch := &actisenseEpoch{number: number, connection: connection}
	emitObservation := func(observation raw.Observation) {
		if b.rawCAN && (observation.Kind == raw.KindFrame || observation.Kind == raw.KindMessage) {
			if !published.Load() || actisense.OperatingMode(epoch.mode.Load()) != b.mode || observation.Kind != raw.KindFrame {
				return
			}
			if (b.mode == actisense.ModeCANPacket) != (observation.DatagramID == actisense.BSTCANFrame) {
				return
			}
		}
		observation.AdapterID = b.adapterID
		observation.NetworkID = b.endpoint
		observation.ConnectionEpoch = epoch.number
		if handler != nil {
			handler(observation)
		}
	}
	epoch.session = actisense.NewSession(actisense.SessionConfig{
		Write: func(writeCtx context.Context, buf []byte) (int, error) {
			return writeActisenseUnitContext(writeCtx, connection, buf)
		},
		OnReadEnd: func() {
			// Invalidate gateway requests before the session wakes a pending
			// writer with its generic closed error.
			if !b.rawCAN {
				b.clearEpoch(epoch)
			}
		},
		OnDatagram: func(datagram actisense.Datagram, matched bool) {
			// A record in the same read as the final mode acknowledgement belongs
			// to the new epoch. Let the handshake publish it before reading on.
			if b.rawCAN && matched && !published.Load() && datagram.Payload[0] == actisense.BEMOperatingMode &&
				actisense.OperatingMode(epoch.mode.Load()) == b.mode {
				<-handshakeFinished
			}
			b.mu.Lock()
			observer := b.messageObserver
			b.mu.Unlock()
			if observer != nil && published.Load() {
				if message, ok, err := actisense.DecodeMessage(datagram); ok && err == nil {
					observer(message)
				}
			}
			ObserveActisenseDatagram(datagram, emitObservation)
		},
		OnResponse: func(response actisense.BEMResponse) {
			if response.BSTID != actisense.BSTBEMResponse || response.BEMID != actisense.BEMOperatingMode || response.ErrorCode != 0 {
				return
			}
			mode, err := actisense.DecodeOperatingMode(response)
			if err != nil {
				return
			}
			if epoch.mode.Swap(uint32(mode)) != uint32(mode) {
				asciiLines = &actisenseCANASCIILines{}
			}
			b.mu.Lock()
			observer := b.modeObserver
			b.mu.Unlock()
			if observer != nil {
				observer(mode)
			}
		},
		OnDiagnostic: func(diagnostic actisense.Diagnostic) {
			b.mu.Lock()
			observer := b.diagnosticObserver
			b.mu.Unlock()
			if observer != nil {
				observer(diagnostic)
			}
			if diagnostic.Kind == actisense.DiagnosticStartup && published.Load() {
				b.mu.Lock()
				b.gatewayResets++
				b.mu.Unlock()
				// A reset reverts volatile mode/list state. Closing this epoch forces
				// reconnect and a complete acknowledged handshake.
				_ = connection.Close()
			}
		},
		OnDecodeError: func(decodeErr actisense.DecodeError) {
			ObserveActisenseDecodeError(decodeErr, emitObservation)
		},
		OnWireBytes: func(direction actisense.WireDirection, timestamp time.Time, data []byte) {
			b.mu.Lock()
			observer := b.wireObserver
			b.mu.Unlock()
			if observer != nil {
				observer(direction, timestamp, data)
			}
		},
		OnUnframed: func(data []byte) {
			if actisense.OperatingMode(epoch.mode.Load()) == actisense.ModeCANPacketASCII {
				asciiLines.feed(data, emitObservation)
			}
		},
	})
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = connection.Close()
		epoch.session.Close(errBusClosed)
		return errBusClosed, false
	}
	b.active = epoch
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if b.active == epoch {
			b.active = nil
		}
		b.mu.Unlock()
	}()
	readErr := make(chan error, 1)
	go func() { readErr <- epoch.session.Run(connection) }()

	b.mu.Lock()
	commandTimeout := b.commandTimeout
	b.mu.Unlock()
	handshakeCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	priorMode, err := epoch.session.GetOperatingMode(handshakeCtx)
	if err == nil {
		epoch.priorMode = priorMode
		if !b.preserveMode && priorMode != b.mode {
			err = epoch.session.SetOperatingMode(handshakeCtx, b.mode)
			epoch.changedMode = err == nil
		}
	}
	cancel()
	if err != nil {
		close(handshakeFinished)
		_ = connection.Close()
		epoch.session.Close(err)
		<-readErr
		return &ActisenseModeSetupError{RequestedMode: b.mode, Err: err}, false
	}

	if !b.publishEpoch(epoch) {
		close(handshakeFinished)
		_ = connection.Close()
		epoch.session.Close(errBusClosed)
		<-readErr
		return errBusClosed, false
	}
	published.Store(true)
	close(handshakeFinished)
	var readResult error
	select {
	case readResult = <-readErr:
	case <-ctx.Done():
		b.restoreEpoch(epoch)
		_ = connection.Close()
		readResult = <-readErr
	}
	published.Store(false)
	// Also cover raw CAN and a reader that exited during the handshake.
	// clearEpoch only notifies once for a published connection.
	b.clearEpoch(epoch)
	epoch.session.Close(readResult)
	b.recordEpochMetrics(epoch.session.Metrics())
	_ = connection.Close()
	return readResult, true
}

func writeActisenseUnit(writer io.Writer, buf []byte) (int, error) {
	written := 0
	for written < len(buf) {
		n, err := writer.Write(buf[written:])
		if n < 0 || n > len(buf)-written {
			return written, fmt.Errorf("actisense: invalid write count %d for %d remaining bytes", n, len(buf)-written)
		}
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// Cancellation closes only this connection epoch. A canceled or partial
// frame cannot safely share its stream with a subsequent write.
func writeActisenseUnitContext(ctx context.Context, connection actisenseConnection, buf []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = connection.Close()
		close(interrupted)
	})
	written, err := writeActisenseUnit(connection, buf)
	if !stop() {
		<-interrupted
	}
	if err != nil {
		_ = connection.Close()
	}
	if cause := ctx.Err(); cause != nil {
		return written, cause
	}
	return written, err
}

func (b *actisenseStreamBus) publishEpoch(epoch *actisenseEpoch) bool {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	observer := b.observer
	b.mu.Unlock()

	if observer != nil {
		observer(true, epoch.number)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.epoch = epoch
	b.acknowledgedEpochs++
	b.broadcastLocked()
	b.readyOnce.Do(func() { close(b.ready) })
	return true
}

func (b *actisenseStreamBus) clearEpoch(epoch *actisenseEpoch) {
	b.mu.Lock()
	if b.epoch != epoch {
		b.mu.Unlock()
		return
	}
	b.epoch = nil
	observer := b.observer
	b.broadcastLocked()
	b.mu.Unlock()
	if observer != nil {
		observer(false, epoch.number)
	}
}

func (b *actisenseStreamBus) awaitEpochContext(ctx context.Context) (*actisenseEpoch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		switch {
		case b.closed:
			b.mu.Unlock()
			return nil, errBusClosed
		case b.epoch != nil:
			epoch := b.epoch
			b.mu.Unlock()
			return epoch, nil
		case b.stopped:
			err := b.stopErr
			b.mu.Unlock()
			if err == nil {
				err = errBusClosed
			}
			return nil, err
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (b *actisenseStreamBus) writeFrame(frame can.Frame) error {
	return b.writeFrameContext(context.Background(), frame)
}

func (b *actisenseStreamBus) writeFrameContext(ctx context.Context, frame can.Frame) error {
	if frame.Length > 8 {
		return fmt.Errorf("actisense: invalid CAN frame length %d", frame.Length)
	}
	if !b.rawCAN {
		return errors.New("actisense: a gateway-owned message session cannot write source-authoritative CAN frames")
	}
	epoch, err := b.awaitEpochContext(ctx)
	if err != nil {
		return err
	}
	if actisense.OperatingMode(epoch.mode.Load()) != b.mode {
		return fmt.Errorf("actisense: raw CAN bus requires acknowledged operating mode %d", b.mode)
	}
	if b.mode == actisense.ModeCANPacketASCII {
		buf, encodeErr := FormatActisenseCANASCII(frame, raw.DirectionTransmitted, 0)
		if encodeErr != nil {
			return encodeErr
		}
		return epoch.session.WriteContext(ctx, buf)
	}
	buf, encodeErr := actisense.EncodeCANFrame(frame, actisense.DirectionTransmitted, 0, 0)
	if encodeErr != nil {
		return encodeErr
	}
	return epoch.session.WriteContext(ctx, buf)
}

func (b *actisenseStreamBus) Request(ctx context.Context, command byte, data []byte) (actisense.BEMResponse, error) {
	epoch, err := b.awaitEpochContext(ctx)
	if err != nil {
		return actisense.BEMResponse{}, err
	}
	return epoch.session.Request(ctx, command, data)
}

func (b *actisenseStreamBus) RequestMulti(ctx context.Context, command byte, data []byte, inactivity time.Duration, complete func([]actisense.BEMResponse) (bool, error)) ([]actisense.BEMResponse, error) {
	epoch, err := b.awaitEpochContext(ctx)
	if err != nil {
		return nil, err
	}
	return epoch.session.RequestMulti(ctx, command, data, inactivity, complete)
}

func (b *actisenseStreamBus) restoreEpoch(epoch *actisenseEpoch) {
	if epoch == nil || !epoch.changedMode {
		return
	}
	epoch.restoreOnce.Do(func() {
		b.mu.Lock()
		commandTimeout := b.commandTimeout
		b.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		defer cancel()
		if err := epoch.session.SetOperatingMode(ctx, epoch.priorMode); err != nil {
			b.log.Warn("actisense: could not restore prior operating mode", "endpoint", b.endpoint, "mode", epoch.priorMode, "error", err)
		}
	})
}

func (b *actisenseStreamBus) recordEpochMetrics(metrics actisense.SessionMetrics) {
	b.mu.Lock()
	mergeActisenseSessionMetrics(&b.completedMetrics, metrics)
	b.mu.Unlock()
}

func cloneActisenseSessionMetrics(metrics actisense.SessionMetrics) actisense.SessionMetrics {
	copy := metrics
	copy.BSTFrames = make(map[byte]uint64, len(metrics.BSTFrames))
	for id, count := range metrics.BSTFrames {
		copy.BSTFrames[id] = count
	}
	return copy
}

func mergeActisenseSessionMetrics(target *actisense.SessionMetrics, value actisense.SessionMetrics) {
	priorCompleted := target.BEMCompleted
	priorTotal := uint64(target.BEMLatencyAverage) * priorCompleted
	valueTotal := uint64(value.BEMLatencyAverage) * value.BEMCompleted
	target.TransportReadCalls += value.TransportReadCalls
	target.TransportReadBytes += value.TransportReadBytes
	target.TransportReadErrors += value.TransportReadErrors
	target.TransportWriteCalls += value.TransportWriteCalls
	target.TransportWriteBytes += value.TransportWriteBytes
	target.TransportWriteErrors += value.TransportWriteErrors
	target.Datagrams += value.Datagrams
	target.UnframedBytes += value.UnframedBytes
	target.FramingErrors += value.FramingErrors
	target.ChecksumErrors += value.ChecksumErrors
	target.LengthErrors += value.LengthErrors
	target.OversizeErrors += value.OversizeErrors
	target.BEMRequests += value.BEMRequests
	target.BEMResponses += value.BEMResponses
	target.BEMCompleted += value.BEMCompleted
	target.BEMCorrelationMisses += value.BEMCorrelationMisses
	target.BEMDuplicateRequests += value.BEMDuplicateRequests
	target.BEMTimeouts += value.BEMTimeouts
	target.BEMDeviceErrors += value.BEMDeviceErrors
	target.BEMNegativeAcks += value.BEMNegativeAcks
	target.BEMResponseTrainOverflows += value.BEMResponseTrainOverflows
	target.BEMInFlight = value.BEMInFlight
	target.BEMMaxInFlight = max(target.BEMMaxInFlight, value.BEMMaxInFlight)
	if target.BEMLatencyMinimum == 0 || value.BEMLatencyMinimum != 0 && value.BEMLatencyMinimum < target.BEMLatencyMinimum {
		target.BEMLatencyMinimum = value.BEMLatencyMinimum
	}
	target.BEMLatencyMaximum = max(target.BEMLatencyMaximum, value.BEMLatencyMaximum)
	if target.BEMCompleted != 0 {
		target.BEMLatencyAverage = time.Duration((priorTotal + valueTotal) / target.BEMCompleted)
	}
	if target.BSTFrames == nil {
		target.BSTFrames = make(map[byte]uint64)
	}
	for id, count := range value.BSTFrames {
		target.BSTFrames[id] += count
	}
}

func (b *actisenseStreamBus) exitError(ctx context.Context) (error, bool) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return nil, true
	}
	if ctx.Err() != nil {
		return ctx.Err(), true
	}
	return nil, false
}

func (b *actisenseStreamBus) broadcastLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *actisenseStreamBus) stop(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.stopped {
		return
	}
	b.stopped = true
	b.stopErr = err
	b.broadcastLocked()
}

func (b *actisenseStreamBus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	epoch := b.epoch
	active := b.active
	close(b.done)
	b.broadcastLocked()
	b.mu.Unlock()
	if epoch == nil {
		if active != nil {
			active.session.Close(errBusClosed)
			return active.connection.Close()
		}
		return nil
	}
	b.restoreEpoch(epoch)
	epoch.session.Close(errBusClosed)
	return epoch.connection.Close()
}

// ActisenseRawTCPBus is a source-authoritative BST-95 raw CAN Bus.
type ActisenseRawTCPBus struct{ stream *actisenseStreamBus }

func NewActisenseRawTCPBus(log *slog.Logger, addr string, reconnect *ReconnectPolicy) *ActisenseRawTCPBus {
	return &ActisenseRawTCPBus{stream: newActisenseTCPStreamBus(log, addr, reconnect, actisense.ModeCANPacket, true)}
}

func (b *ActisenseRawTCPBus) Run(ctx context.Context, handler func(can.Frame)) error {
	return b.stream.Run(ctx, handler)
}
func (b *ActisenseRawTCPBus) RunObservations(ctx context.Context, handler func(raw.Observation)) error {
	return b.stream.RunObservations(ctx, handler)
}
func (b *ActisenseRawTCPBus) WriteFrame(frame can.Frame) error { return b.stream.writeFrame(frame) }
func (b *ActisenseRawTCPBus) WriteFrameContext(ctx context.Context, frame can.Frame) error {
	return b.stream.writeFrameContext(ctx, frame)
}
func (b *ActisenseRawTCPBus) SetConnectionObserver(observer func(bool, uint64)) {
	b.stream.SetConnectionObserver(observer)
}
func (b *ActisenseRawTCPBus) Ready() <-chan struct{} { return b.stream.Ready() }
func (b *ActisenseRawTCPBus) Close() error           { return b.stream.Close() }
func (b *ActisenseRawTCPBus) Metrics() ActisenseGatewayMetrics {
	return b.stream.Metrics()
}

// ActisenseCANASCIITCPBus is a source-authoritative mode-6 CAN ASCII Bus.
// Binary BEM control replies are demultiplexed from ASCII frame lines.
type ActisenseCANASCIITCPBus struct{ stream *actisenseStreamBus }

func NewActisenseCANASCIITCPBus(log *slog.Logger, addr string, reconnect *ReconnectPolicy) *ActisenseCANASCIITCPBus {
	return &ActisenseCANASCIITCPBus{stream: newActisenseTCPStreamBus(log, addr, reconnect, actisense.ModeCANPacketASCII, true)}
}

func (b *ActisenseCANASCIITCPBus) Run(ctx context.Context, handler func(can.Frame)) error {
	return b.stream.Run(ctx, handler)
}
func (b *ActisenseCANASCIITCPBus) RunObservations(ctx context.Context, handler func(raw.Observation)) error {
	return b.stream.RunObservations(ctx, handler)
}
func (b *ActisenseCANASCIITCPBus) WriteFrame(frame can.Frame) error {
	return b.stream.writeFrame(frame)
}
func (b *ActisenseCANASCIITCPBus) WriteFrameContext(ctx context.Context, frame can.Frame) error {
	return b.stream.writeFrameContext(ctx, frame)
}
func (b *ActisenseCANASCIITCPBus) SetConnectionObserver(observer func(bool, uint64)) {
	b.stream.SetConnectionObserver(observer)
}
func (b *ActisenseCANASCIITCPBus) Ready() <-chan struct{} { return b.stream.Ready() }
func (b *ActisenseCANASCIITCPBus) Close() error           { return b.stream.Close() }
func (b *ActisenseCANASCIITCPBus) Metrics() ActisenseGatewayMetrics {
	return b.stream.Metrics()
}
