package n2k

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/internal/framer"
	"github.com/open-ships/n2k/pgn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_NewClient_Validation(t *testing.T) {
	t.Run("no sources returns error", func(t *testing.T) {
		_, err := NewClient(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least one source")
	})

	t.Run("replay source succeeds", func(t *testing.T) {
		c, err := NewClient(context.Background(), Replay(nil))
		require.NoError(t, err)
		require.NotNil(t, c)
		assert.NoError(t, c.Close())
	})

	t.Run("with explicit source address", func(t *testing.T) {
		c, err := NewClient(context.Background(), Replay(nil), WithSourceAddress(42))
		require.NoError(t, err)
		assert.Equal(t, uint8(42), c.sourceAddr)
		assert.NoError(t, c.Close())
	})

	t.Run("with custom device name", func(t *testing.T) {
		name := DeviceName{
			IndustryGroup:    4,
			ManufacturerCode: 1234,
			DeviceClass:      25,
			DeviceFunction:   130,
			IdentityNumber:   99999,
		}
		c, err := NewClient(context.Background(), Replay(nil), WithName(name))
		require.NoError(t, err)
		assert.Equal(t, name.Pack(true), c.deviceName)
		assert.NoError(t, c.Close())
	})

	t.Run("explicit address clears arbitrary-address flag", func(t *testing.T) {
		name := DeviceName{IndustryGroup: 4, IdentityNumber: 42}
		c, err := NewClient(context.Background(), Replay(nil), WithName(name), WithSourceAddress(42))
		require.NoError(t, err)
		assert.Equal(t, name.Pack(false), c.deviceName)
		assert.NoError(t, c.Close())
	})
}

func TestNewClient_Replay_BadFilterFailsEagerly(t *testing.T) {
	_, err := NewClient(context.Background(), Replay(nil), Filter("((("))
	if err == nil {
		t.Fatal("expected eager filter compile error for replay client")
	}
}

func TestClient_Write_EncodesAndFrames(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	heading := uint64(15000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	msg.Info.Priority = ptrUint8(2)

	wr := c.Write(msg)
	err = wr.Wait()
	require.NoError(t, err)

	frames := c.WrittenFrames()
	require.Len(t, frames, 1, "VesselHeading is a single-frame PGN")

	// Verify the CAN ID encodes the correct PGN, priority, and source.
	expectedID := framer.BuildCANID(127250, 2, 0, 255)
	assert.Equal(t, expectedID, frames[0].ID)
}

func TestClient_Write_UsesPriorityFromInfo(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil), WithSourceAddress(10))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	heading := uint64(5000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	msg.Info.Priority = ptrUint8(3)

	wr := c.Write(msg)
	require.NoError(t, wr.Wait())

	frames := c.WrittenFrames()
	require.Len(t, frames, 1)

	expectedID := framer.BuildCANID(127250, 3, 10, 255)
	assert.Equal(t, expectedID, frames[0].ID)
}

func TestClient_Write_DefaultPriority(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	heading := uint64(5000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
		// Priority left nil => default to 6
	}

	wr := c.Write(msg)
	require.NoError(t, wr.Wait())

	frames := c.WrittenFrames()
	require.Len(t, frames, 1)

	expectedID := framer.BuildCANID(127250, 6, 0, 255)
	assert.Equal(t, expectedID, frames[0].ID)
}

func TestClient_Write_NoEncoder(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	// UnknownPGN is a decoded fallback, not a serializable PGN struct.
	msg := &pgn.UnknownPGN{}
	msg.Info.PGN = 999999

	wr := c.Write(msg)
	err = wr.Wait()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not implement pgn.PGN")
}

func TestClient_Write_AfterClose(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)

	require.NoError(t, c.Close())

	heading := uint64(10000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	wr := c.Write(msg)
	err = wr.Wait()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "closed")
}

func TestClient_WriteRejectsNilMessages(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	assert.Error(t, c.Write(nil).Wait())
	var typedNil *pgn.VesselHeading
	assert.Error(t, c.Write(typedNil).Wait())
}

func TestClient_WriteQueueFullIsImmediate(t *testing.T) {
	c := &Client{writeCh: make(chan writeJob, 1)}
	first := c.Write(&pgn.VesselHeading{})
	second := c.Write(&pgn.VesselHeading{})

	select {
	case <-second.Done():
		assert.ErrorIs(t, second.Wait(), ErrWriteQueueFull)
	case <-time.After(time.Second):
		t.Fatal("saturated Write blocked instead of returning ErrWriteQueueFull")
	}
	job := <-c.writeCh
	assert.Same(t, first, job.result)
}

func TestClient_Replay_Receive(t *testing.T) {
	// Build a pre-encoded VesselHeading frame for replay.
	heading := uint64(15000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	payload, err := msg.EncodePayload()
	require.NoError(t, err)

	canID := framer.BuildCANID(127250, 2, 42, 255)
	frame := framer.FrameSingle(canID, payload)

	c, err := NewClient(context.Background(), Replay([]can.Frame{frame}))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	var received []pgn.Message
	for msg, err := range c.Receive() {
		require.NoError(t, err)
		received = append(received, msg)
	}
	require.Len(t, received, 1)

	vh, ok := received[0].(*pgn.VesselHeading)
	require.True(t, ok, "expected *pgn.VesselHeading, got %T", received[0])
	require.NotNil(t, vh.Heading)
	assert.Equal(t, uint64(15000), *vh.Heading)
}

func TestClient_Scanner(t *testing.T) {
	heading := uint64(20000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	payload, err := msg.EncodePayload()
	require.NoError(t, err)

	canID := framer.BuildCANID(127250, 2, 42, 255)
	frame := framer.FrameSingle(canID, payload)

	c, err := NewClient(context.Background(), Replay([]can.Frame{frame}))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	s := c.Scanner()
	require.True(t, s.Next())
	vh, ok := s.Message().(*pgn.VesselHeading)
	require.True(t, ok, "expected *pgn.VesselHeading, got %T", s.Message())
	require.NotNil(t, vh.Heading)
	assert.Equal(t, uint64(20000), *vh.Heading)
	assert.False(t, s.Next())
	assert.NoError(t, s.Err())
}

func TestClient_Close_Idempotent(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)

	// Close multiple times, no panic.
	assert.NoError(t, c.Close())
	assert.NoError(t, c.Close())
	assert.NoError(t, c.Close())
}

func TestClient_WrittenFrames_Empty(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	frames := c.WrittenFrames()
	assert.Empty(t, frames)
}

func TestClient_MultipleWrites(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil), WithSourceAddress(5))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	heading := uint64(1000)
	for i := 0; i < 3; i++ {
		msg := &pgn.VesselHeading{
			Heading: &heading,
		}
		msg.Info.Priority = ptrUint8(2)
		wr := c.Write(msg)
		require.NoError(t, wr.Wait())
	}

	frames := c.WrittenFrames()
	assert.Len(t, frames, 3)
}

func TestClient_Write_FastPacket(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil), WithSourceAddress(10))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	// ProductInformation (PGN 126996) is a fast-packet PGN. Its string fields
	// produce a payload larger than 8 bytes, exercising the fast-packet framing path.
	ver := uint64(200)
	code := uint64(1234)
	cert := uint64(1)
	load := uint64(1)
	msg := &pgn.ProductInformation{
		Nmea2000Version:     &ver,
		ProductCode:         &code,
		ModelId:             "TestModel",
		SoftwareVersionCode: "1.0",
		ModelVersion:        "v1",
		ModelSerialCode:     "SN001",
		CertificationLevel:  &cert,
		LoadEquivalency:     &load,
	}
	msg.Info.Priority = ptrUint8(6)

	wr := c.Write(msg)
	require.NoError(t, wr.Wait())

	frames := c.WrittenFrames()
	require.Greater(t, len(frames), 1, "fast-packet PGN should produce multiple frames")

	// Verify frame 0 has the fast-packet header structure:
	// Data[0] = (seqId<<5 | frameNum), Data[1] = total length
	f0 := frames[0]
	frameNum := f0.Data[0] & 0x1F
	assert.Equal(t, uint8(0), frameNum, "first frame should have frame number 0")
	totalLen := f0.Data[1]
	assert.Greater(t, totalLen, uint8(8), "total payload length should exceed 8 bytes")

	// All frames should share the same CAN ID.
	for i, f := range frames {
		assert.Equal(t, f0.ID, f.ID, "frame %d should have same CAN ID as frame 0", i)
	}
}

func TestClient_Write_SmallFastPacketPayload_UsesFastPacketFraming(t *testing.T) {
	ctx := context.Background()

	// GnssSatsInView (PGN 129540) is a fast-packet PGN. An empty value (no
	// satellites in the repeating group) encodes to a 3-byte payload -- well
	// under the 8-byte single-frame threshold. Fast PGNs must still carry the
	// fast-packet sequence/length header even when the payload is this small,
	// or the reader will misparse Data[0]/Data[1] as raw payload bytes.
	writer, err := NewClient(ctx, Replay(nil))
	require.NoError(t, err)
	defer func() { _ = writer.Close() }()

	wr := writer.Write(&pgn.GnssSatsInView{})
	require.NoError(t, wr.Wait())

	frames := writer.WrittenFrames()
	require.Len(t, frames, 1, "a 3-byte payload fits in a single fast-packet frame")

	f0 := frames[0]
	seqID, frameNum := framer.FastPacketSeqFrame(f0.Data[0])
	_ = seqID
	assert.Equal(t, uint8(0), frameNum, "Data[0] must be a fast-packet header with frame number 0")
	assert.Equal(t, uint8(3), f0.Data[1], "Data[1] must be the total payload length (3)")

	// Round-trip: feed the captured frame back through Replay + Receive and
	// confirm it decodes cleanly on the other end.
	var decoded []pgn.Message
	for msg, err := range Receive(ctx, Replay(frames)) {
		require.NoError(t, err)
		decoded = append(decoded, msg)
	}
	require.Len(t, decoded, 1, "should decode exactly 1 GnssSatsInView from the captured frame")

	sats, ok := decoded[0].(*pgn.GnssSatsInView)
	require.True(t, ok, "expected *pgn.GnssSatsInView, got %T", decoded[0])
	assert.Empty(t, sats.Repeating1, "empty repeating group should round-trip as empty")
}

func TestClient_CANSource_NoLongerStubbed(t *testing.T) {
	// CAN("can0") should attempt to construct a bus client, not error with
	// "not yet implemented". On a machine without can0, it will fail with a
	// hardware error — but NOT "not yet implemented".
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err := NewClient(ctx, CAN("can_nonexistent_99"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not yet implemented",
		"should no longer return the old stub error")
}

// --- Pointer helpers for building test PGN structs ---

func ptrUint8(v uint8) *uint8    { return &v }
func ptrUint64(v uint64) *uint64 { return &v }

// --- End-to-end integration tests (write -> read round-trip) ---

func TestClient_RoundTrip_SingleFrame(t *testing.T) {
	ctx := context.Background()

	// 1. Build a VesselHeading with known values.
	original := &pgn.VesselHeading{
		Sid:     ptrUint64(0),
		Heading: ptrUint64(15708),
	}
	original.Info.Priority = ptrUint8(2)

	// 2. Write via client.
	writer, err := NewClient(ctx, Replay(nil))
	require.NoError(t, err)
	defer func() { _ = writer.Close() }()

	wr := writer.Write(original)
	require.NoError(t, wr.Wait())

	// 3. Get captured frames.
	frames := writer.WrittenFrames()
	require.Len(t, frames, 1, "VesselHeading should produce exactly 1 frame")

	// 4. Feed frames into a new Receive to decode them.
	var decoded []pgn.Message
	for msg, err := range Receive(ctx, Replay(frames)) {
		require.NoError(t, err)
		decoded = append(decoded, msg)
	}
	require.Len(t, decoded, 1, "should decode exactly 1 message from the captured frames")

	// 5. Assert the decoded VesselHeading matches.
	vh, ok := decoded[0].(*pgn.VesselHeading)
	require.True(t, ok, "expected *pgn.VesselHeading, got %T", decoded[0])

	require.NotNil(t, vh.Heading, "Heading should not be nil")
	assert.Equal(t, uint64(15708), *vh.Heading, "Heading should round-trip")

	require.NotNil(t, vh.Sid, "Sid should not be nil")
	assert.Equal(t, uint64(0), *vh.Sid, "Sid should match")
}

func TestClient_RoundTrip_FastPacket(t *testing.T) {
	ctx := context.Background()

	// 1. Build a ProductInformation with known values.
	original := &pgn.ProductInformation{
		Nmea2000Version:     ptrUint64(200),
		ProductCode:         ptrUint64(42),
		ModelId:             "TestModel",
		SoftwareVersionCode: "1.0.0",
		ModelVersion:        "v2",
		ModelSerialCode:     "SN12345",
		CertificationLevel:  ptrUint64(1),
		LoadEquivalency:     ptrUint64(1),
	}
	original.Info.Priority = ptrUint8(6)

	// 2. Write via client -- should produce multiple frames (fast-packet).
	writer, err := NewClient(ctx, Replay(nil))
	require.NoError(t, err)
	defer func() { _ = writer.Close() }()

	wr := writer.Write(original)
	require.NoError(t, wr.Wait())

	// 3. Get captured frames, verify more than 1 frame.
	frames := writer.WrittenFrames()
	require.Greater(t, len(frames), 1, "ProductInformation is fast-packet and must produce multiple frames")

	// 4. Feed frames into Receive to decode.
	var decoded []pgn.Message
	for msg, err := range Receive(ctx, Replay(frames)) {
		require.NoError(t, err)
		decoded = append(decoded, msg)
	}
	require.Len(t, decoded, 1, "should decode exactly 1 ProductInformation from the captured frames")

	// 5. Assert decoded ProductInformation matches.
	pi, ok := decoded[0].(*pgn.ProductInformation)
	require.True(t, ok, "expected *pgn.ProductInformation, got %T", decoded[0])

	require.NotNil(t, pi.ProductCode, "ProductCode should not be nil")
	assert.Equal(t, uint64(42), *pi.ProductCode, "ProductCode should match")

	require.NotNil(t, pi.Nmea2000Version, "Nmea2000Version should not be nil")
	assert.Equal(t, uint64(200), *pi.Nmea2000Version, "Nmea2000Version should round-trip")

	// String fields are fixed-width on the wire, so decoded strings may have trailing padding.
	trimmed := func(s string) string {
		return strings.TrimRightFunc(s, func(r rune) bool {
			return r == 0x00 || r == 0xFF || r == '@' || r == ' ' || r == 0xFFFD
		})
	}

	assert.Equal(t, "TestModel", trimmed(pi.ModelId), "ModelId should match after trimming padding")
	assert.Equal(t, "1.0.0", trimmed(pi.SoftwareVersionCode), "SoftwareVersionCode should match")
	assert.Equal(t, "v2", trimmed(pi.ModelVersion), "ModelVersion should match")
	assert.Equal(t, "SN12345", trimmed(pi.ModelSerialCode), "ModelSerialCode should match")

	require.NotNil(t, pi.CertificationLevel, "CertificationLevel should not be nil")
	assert.Equal(t, uint64(1), *pi.CertificationLevel, "CertificationLevel should match")

	require.NotNil(t, pi.LoadEquivalency, "LoadEquivalency should not be nil")
	assert.Equal(t, uint64(1), *pi.LoadEquivalency, "LoadEquivalency should match")
}

func TestClient_Write_FIFO_Ordering(t *testing.T) {
	ctx := context.Background()

	// 1. Create client with source address 5.
	writer, err := NewClient(ctx, Replay(nil), WithSourceAddress(5))
	require.NoError(t, err)
	defer func() { _ = writer.Close() }()

	// 2. Write 10 VesselHeading messages sequentially.
	const count = 10
	for i := 0; i < count; i++ {
		msg := &pgn.VesselHeading{
			Sid:     ptrUint64(uint64(i)),
			Heading: ptrUint64(uint64(i) * 1000),
		}
		msg.Info.Priority = ptrUint8(2)
		wr := writer.Write(msg)
		require.NoError(t, wr.Wait(), "write %d should succeed", i)
	}

	// 3. Get all captured frames.
	frames := writer.WrittenFrames()
	require.Len(t, frames, count, "each single-frame VesselHeading should produce 1 frame")

	// 4. Verify frames have consistent CAN IDs (all identical since same PGN/priority/source).
	expectedID := framer.BuildCANID(127250, 2, 5, 255)
	for i, f := range frames {
		assert.Equal(t, expectedID, f.ID, "frame %d should have expected CAN ID", i)
	}

	// 5. Feed all frames into Receive, verify 10 messages come out in order.
	var decoded []*pgn.VesselHeading
	for msg, err := range Receive(ctx, Replay(frames)) {
		require.NoError(t, err)
		vh, ok := msg.(*pgn.VesselHeading)
		require.True(t, ok, "expected *pgn.VesselHeading, got %T", msg)
		decoded = append(decoded, vh)
	}
	require.Len(t, decoded, count, "should decode exactly %d messages", count)

	// Verify ordering: each message's Sid should match its sequence position.
	for i, vh := range decoded {
		require.NotNil(t, vh.Sid, "message %d Sid should not be nil", i)
		assert.Equal(t, uint64(i), *vh.Sid, "message %d Sid should reflect write order", i)

		require.NotNil(t, vh.Heading, "message %d Heading should not be nil", i)
		assert.Equal(t, uint64(i)*1000, *vh.Heading, "message %d Heading should match write order", i)
	}
}

// --- Mock bus for bus path tests ---

// mockBus implements n2k.Bus.
type mockBus struct {
	mu      sync.Mutex
	inbound chan can.Frame
	written []can.Frame
	closed  bool
}

func newMockBus() *mockBus { return &mockBus{inbound: make(chan can.Frame, 64)} }

func (m *mockBus) Run(ctx context.Context, handler func(can.Frame)) error {
	for {
		select {
		case f := <-m.inbound:
			handler(f)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *mockBus) WriteFrame(f can.Frame) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.written = append(m.written, f)
	return nil
}

func (m *mockBus) Close() error { m.mu.Lock(); defer m.mu.Unlock(); m.closed = true; return nil }

func (m *mockBus) getWritten() []can.Frame {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]can.Frame, len(m.written))
	copy(out, m.written)
	return out
}

// Compile-time proof that Bus is implementable with only public types.
var _ Bus = (*mockBus)(nil)

// terminatingBus lets tests end Bus.Run independently of context cancellation.
// It implements ReadyBus so startup does not depend on scheduler timing.
type terminatingBus struct {
	ready     chan struct{}
	terminate chan error
	closed    chan struct{}
	once      sync.Once
	mu        sync.Mutex
	written   []can.Frame
}

func newTerminatingBus() *terminatingBus {
	return &terminatingBus{
		ready:     make(chan struct{}),
		terminate: make(chan error, 1),
		closed:    make(chan struct{}),
	}
}

func (b *terminatingBus) Ready() <-chan struct{} { return b.ready }

func (b *terminatingBus) Run(ctx context.Context, _ func(can.Frame)) error {
	b.once.Do(func() { close(b.ready) })
	select {
	case err := <-b.terminate:
		return err
	case <-b.closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *terminatingBus) WriteFrame(f can.Frame) error {
	b.mu.Lock()
	b.written = append(b.written, f)
	b.mu.Unlock()
	return nil
}

func (b *terminatingBus) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
	return nil
}

var _ Bus = (*terminatingBus)(nil)
var _ ReadyBus = (*terminatingBus)(nil)

func TestClient_BusFailurePropagatesToReadersAndWriters(t *testing.T) {
	b := newTerminatingBus()
	c, err := NewClient(context.Background(),
		WithBus(b),
		WithClaimTimeout(20*time.Millisecond),
		WithHeartbeatInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	scanner := c.Scanner()
	defer func() { _ = scanner.Close() }()

	want := errors.New("adapter disconnected")
	b.terminate <- want
	require.Eventually(t, func() bool { return c.ctx.Err() != nil }, time.Second, time.Millisecond)

	assert.False(t, scanner.Next())
	assert.ErrorIs(t, scanner.Err(), want)
	assert.ErrorIs(t, c.Write(&pgn.VesselHeading{}).Wait(), want)
}

func TestClient_UnexpectedCleanBusStopIsTerminal(t *testing.T) {
	b := newTerminatingBus()
	c, err := NewClient(context.Background(),
		WithBus(b),
		WithClaimTimeout(20*time.Millisecond),
		WithHeartbeatInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	b.terminate <- nil
	require.Eventually(t, func() bool { return c.ctx.Err() != nil }, time.Second, time.Millisecond)
	err = c.Write(&pgn.VesselHeading{}).Wait()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped unexpectedly")
}

// blockingBus simulates a reconnecting transport whose writes park during an
// outage — mirroring tcpLink.await(), which blocks a write while the gateway
// connection is down and releases it only on reconnect or Close. Writes
// succeed until startOutage is called; after that they block until Close.
type blockingBus struct {
	mu       sync.Mutex
	outage   bool
	written  []can.Frame
	closed   chan struct{}
	closeOne sync.Once
}

func newBlockingBus() *blockingBus { return &blockingBus{closed: make(chan struct{})} }

func (b *blockingBus) startOutage() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.outage = true
}

func (b *blockingBus) Run(ctx context.Context, _ func(can.Frame)) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closed:
		return nil
	}
}

func (b *blockingBus) WriteFrame(f can.Frame) error {
	b.mu.Lock()
	if !b.outage {
		b.written = append(b.written, f)
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	// Park until Close, as the real bus parks a write during a reconnect outage.
	<-b.closed
	return errors.New("n2k: bus closed")
}

func (b *blockingBus) Close() error {
	b.closeOne.Do(func() { close(b.closed) })
	return nil
}

var _ Bus = (*blockingBus)(nil)

// TestClient_CloseDuringReconnectOutage reproduces the shutdown deadlock: a
// write parked in the bus during a reconnect outage must not stall Close.
func TestClient_CloseDuringReconnectOutage(t *testing.T) {
	b := newBlockingBus()
	c, err := NewClient(context.Background(),
		WithBus(b),
		WithClaimTimeout(250*time.Millisecond),
	)
	require.NoError(t, err)

	// The gateway drops and stays down, so further writes park in the bus.
	b.startOutage()

	// Issue a write that parks in the write loop (like a heartbeat mid-outage).
	heading := uint64(15000)
	c.Write(&pgn.VesselHeading{Heading: &heading})
	time.Sleep(50 * time.Millisecond) // let the write reach and park in the bus

	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Close deadlocked with a write parked during a reconnect outage")
	}
}

// TestClient_NewClientFailsWhenGatewayUnreachable confirms NewClient fails at
// the claim timeout — rather than hanging — when the initial address-claim
// write cannot complete because the gateway never connects.
func TestClient_NewClientFailsWhenGatewayUnreachable(t *testing.T) {
	b := newBlockingBus()
	b.startOutage() // the initial address-claim write will park

	done := make(chan error, 1)
	go func() {
		_, err := NewClient(context.Background(),
			WithBus(b),
			WithClaimTimeout(100*time.Millisecond),
		)
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unreachable")
	case <-time.After(2 * time.Second):
		t.Fatal("NewClient hung when the gateway was unreachable")
	}
	_ = b.Close()
}

// panicBus is a Bus whose WriteFrame panics, modelling a misbehaving transport
// that faults instead of returning an error on write.
type panicBus struct {
	closed   chan struct{}
	closeOne sync.Once
}

func newPanicBus() *panicBus { return &panicBus{closed: make(chan struct{})} }

func (b *panicBus) Run(ctx context.Context, _ func(can.Frame)) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closed:
		return nil
	}
}

func (b *panicBus) WriteFrame(can.Frame) error { panic("bus write faulted") }

func (b *panicBus) Close() error {
	b.closeOne.Do(func() { close(b.closed) })
	return nil
}

var _ Bus = (*panicBus)(nil)

// TestClient_NewClientReturnsErrorOnClaimPanic confirms that a Bus panicking on
// the initial address-claim write surfaces as an error from NewClient rather
// than crashing the process. The claim runs on an n2k-owned goroutine, so
// without an in-goroutine recover the panic would be unrecoverable by the
// caller and take down the whole program.
func TestClient_NewClientReturnsErrorOnClaimPanic(t *testing.T) {
	b := newPanicBus()

	done := make(chan error, 1)
	go func() {
		_, err := NewClient(context.Background(),
			WithBus(b),
			WithClaimTimeout(250*time.Millisecond),
		)
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "panic writing message")
	case <-time.After(2 * time.Second):
		t.Fatal("NewClient hung when the bus panicked on write")
	}
	_ = b.Close()
}

// togglePanicBus is a Bus whose writes succeed until armed, then panic. It lets
// a client start normally (the initial claim writes must succeed) and then
// models a transport that begins faulting on write mid-session.
type togglePanicBus struct {
	mu       sync.Mutex
	armed    bool
	written  []can.Frame
	inbound  chan can.Frame
	closed   chan struct{}
	closeOne sync.Once
}

func newTogglePanicBus() *togglePanicBus {
	return &togglePanicBus{inbound: make(chan can.Frame, 64), closed: make(chan struct{})}
}

func (b *togglePanicBus) arm()    { b.mu.Lock(); b.armed = true; b.mu.Unlock() }
func (b *togglePanicBus) disarm() { b.mu.Lock(); b.armed = false; b.mu.Unlock() }

func (b *togglePanicBus) Run(ctx context.Context, handler func(can.Frame)) error {
	for {
		select {
		case f := <-b.inbound:
			handler(f)
		case <-ctx.Done():
			return ctx.Err()
		case <-b.closed:
			return nil
		}
	}
}

func (b *togglePanicBus) WriteFrame(f can.Frame) error {
	b.mu.Lock()
	if b.armed {
		b.mu.Unlock()
		panic("bus write faulted")
	}
	b.written = append(b.written, f)
	b.mu.Unlock()
	return nil
}

func (b *togglePanicBus) getWritten() []can.Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]can.Frame, len(b.written))
	copy(out, b.written)
	return out
}

func (b *togglePanicBus) Close() error {
	b.closeOne.Do(func() { close(b.closed) })
	return nil
}

var _ Bus = (*togglePanicBus)(nil)

// TestClient_WritePanicBecomesTerminal confirms a panicking Bus.WriteFrame is
// contained without crashing the process and transitions the client to a
// terminal state instead of leaving a half-alive node.
func TestClient_WritePanicBecomesTerminal(t *testing.T) {
	b := newTogglePanicBus()
	c, err := NewClient(context.Background(),
		WithBus(b),
		WithClaimTimeout(50*time.Millisecond),
		WithHeartbeatInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.True(t, waitFor(t, time.Second, func() bool { return len(b.getWritten()) >= 2 }))

	heading := uint64(15000)

	// Armed: the write faults. The result must surface the panic as an error.
	b.arm()
	err = c.Write(&pgn.VesselHeading{Heading: &heading}).Wait()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "panic writing message")

	// Disarmed: later writes still fail with the terminal runtime error.
	b.disarm()
	require.Error(t, c.Err())
	require.Error(t, c.Write(&pgn.VesselHeading{Heading: &heading}).Wait())
}

// TestClient_ReadPathWritePanicBecomesTerminal confirms a panicking defensive
// claim on the read path is surfaced instead of being a log-only failure.
func TestClient_ReadPathWritePanicBecomesTerminal(t *testing.T) {
	b := newTogglePanicBus()
	c, err := NewClient(context.Background(),
		WithBus(b),
		WithClaimTimeout(50*time.Millisecond),
		WithHeartbeatInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	c.mu.Lock()
	addr := c.sourceAddr
	c.mu.Unlock()
	// Let startup enumeration leave the advisory protocol lane before arming
	// the transport fault, so this test isolates the defensive claim path.
	require.True(t, waitFor(t, time.Second, func() bool { return len(b.getWritten()) >= 2 }))

	// Armed: handling this frame writes a defensive claim inline, which panics.
	b.arm()
	b.inbound <- isoRequestFrame(60928, 0x42, addr)
	ok := waitFor(t, 2*time.Second, func() bool { return c.Err() != nil })
	require.True(t, ok, "defensive-claim panic should become terminal")
	assert.Contains(t, c.Err().Error(), "panic writing message")
}

func TestClient_AddressClaim(t *testing.T) {
	mb := newMockBus()

	c, err := NewClient(context.Background(),
		WithBus(mb),
		WithClaimTimeout(250*time.Millisecond),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	// The first written frame should be an address claim (PGN 60928).
	written := mb.getWritten()
	require.NotEmpty(t, written, "client should have written at least one frame (address claim)")

	// Parse the CAN ID to extract the PGN properly (accounting for addressed PGNs).
	firstFrame := written[0]
	rawPGN := (firstFrame.ID & 0x3FFFF00) >> 8
	pduFormat := uint8((rawPGN >> 8) & 0xFF)
	if pduFormat < 240 {
		rawPGN &= 0xFFF00 // mask off destination byte for addressed PGNs
	}
	assert.Equal(t, uint32(60928), rawPGN, "first frame should be address claim PGN 60928")
}

func TestClient_Write(t *testing.T) {
	mb := newMockBus()

	c, err := NewClient(context.Background(),
		WithBus(mb),
		WithClaimTimeout(250*time.Millisecond),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	heading := uint64(15000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	msg.Info.Priority = ptrUint8(2)

	wr := c.Write(msg)
	require.NoError(t, wr.Wait())

	// Find the VesselHeading frame in the written frames (skip address claim frames).
	written := mb.getWritten()
	var found bool
	for _, f := range written {
		framePGN := (f.ID & 0x3FFFF00) >> 8
		if framePGN == 127250 {
			found = true
			break
		}
	}
	assert.True(t, found, "should find a VesselHeading (PGN 127250) frame in written frames")
}

func TestClient_Receive(t *testing.T) {
	mb := newMockBus()

	c, err := NewClient(context.Background(),
		WithBus(mb),
		WithClaimTimeout(250*time.Millisecond),
	)
	require.NoError(t, err)

	// Build and inject a VesselHeading frame into the mock bus.
	heading := uint64(15000)
	msg := &pgn.VesselHeading{
		Heading: &heading,
	}
	payload, err := msg.EncodePayload()
	require.NoError(t, err)

	canID := framer.BuildCANID(127250, 2, 42, 255)
	frame := framer.FrameSingle(canID, payload)

	// Inject the frame into the mock bus inbound channel.
	mb.inbound <- frame

	// Read messages via msgCh until we get a VesselHeading (skip address claim
	// echoes that may arrive first from the claimer's own WriteFrame calls).
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var received *pgn.VesselHeading
	done := make(chan struct{})
	go func() {
		defer close(done)
		for m, err := range c.Receive() {
			if err != nil {
				return
			}
			if vh, ok := m.(*pgn.VesselHeading); ok {
				received = vh
				return
			}
		}
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for VesselHeading message")
	}

	require.NotNil(t, received, "should have received a decoded VesselHeading")
	require.NotNil(t, received.Heading)
	assert.Equal(t, uint64(15000), *received.Heading)

	_ = c.Close()
}

func TestClient_FilterPGN(t *testing.T) {
	mb := newMockBus()

	// Filter: only accept PGN 127250 (VesselHeading).
	c, err := NewClient(context.Background(),
		WithBus(mb),
		WithClaimTimeout(250*time.Millisecond),
		Filter("pgn == 127250"),
	)
	require.NoError(t, err)

	// Build a VesselHeading frame (should pass filter).
	heading := uint64(15000)
	payload, err := (&pgn.VesselHeading{Heading: &heading}).EncodePayload()
	require.NoError(t, err)
	headingFrame := framer.FrameSingle(framer.BuildCANID(127250, 2, 42, 255), payload)

	// Build a SystemTime frame PGN 126992 (should be filtered out).
	sysPayload, err := (&pgn.SystemTime{}).EncodePayload()
	require.NoError(t, err)
	sysFrame := framer.FrameSingle(framer.BuildCANID(126992, 3, 42, 255), sysPayload)

	// Send the SystemTime first, then VesselHeading.
	mb.inbound <- sysFrame
	mb.inbound <- headingFrame

	// We should only receive VesselHeading.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var received pgn.Message
	done := make(chan struct{})
	go func() {
		defer close(done)
		for m, err := range c.Receive() {
			if err != nil {
				return
			}
			received = m
			return
		}
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for message")
	}

	require.NotNil(t, received)
	_, ok := received.(*pgn.VesselHeading)
	assert.True(t, ok, "expected VesselHeading, got %T", received)

	_ = c.Close()
}

// nonPGNMessage implements pgn.Message but not pgn.PGN, to prove the write
// path rejects it without panicking (the old reflection panicked on missing
// Info fields).
type nonPGNMessage struct{}

func (nonPGNMessage) PGNNumber() uint32 { return 127250 }

func TestClient_Write_NonPGNMessageErrors(t *testing.T) {
	ctx := context.Background()
	c, err := NewClient(ctx, Replay(nil))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	res := c.Write(nonPGNMessage{})
	if err := res.Wait(); err == nil {
		t.Fatal("expected error writing a non-PGN message, got nil")
	}
}

type testWireMessage struct {
	payload []byte
	info    pgn.MessageInfo
	pgn     uint32
}

func (m *testWireMessage) PGNNumber() uint32                { return m.pgn }
func (m *testWireMessage) MessageInfo() pgn.MessageInfo     { return m.info }
func (m *testWireMessage) SetMessageInfo(i pgn.MessageInfo) { m.info = i }
func (m *testWireMessage) DecodePayload([]uint8) error      { return nil }
func (m *testWireMessage) EncodePayload() ([]uint8, error)  { return m.payload, nil }

func TestClient_Write_RejectsNonCanonicalPGNs(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	tests := []struct {
		name string
		pgn  uint32
	}{
		{name: "outside 18-bit range", pgn: 0x40000},
		{name: "reserved CAN-ID bit", pgn: 0x20000},
		{name: "PDU1 group extension", pgn: 0xEA01},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := c.Write(&testWireMessage{pgn: tc.pgn}).Wait()
			require.Error(t, err)
		})
	}
}

func TestClient_Write_RejectsAddressedPDU2(t *testing.T) {
	c, err := NewClient(context.Background(), Replay(nil))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	msg := &testWireMessage{
		pgn:  127250,
		info: pgn.MessageInfo{TargetId: pgn.Target(42)},
	}
	err = c.Write(msg).Wait()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PDU2")
}

// --- MessageWriter bus path ---

// mockMessageBus is a mockBus that also implements MessageWriter, like the
// Actisense gateway bus: whole-message writes bypass CAN framing.
type mockMessageBus struct {
	mockBus
	messages []writtenMessage
}

type writtenMessage struct {
	pgn      uint32
	priority uint8
	source   uint8
	dest     uint8
	payload  []byte
}

func (m *mockMessageBus) WriteMessage(pgnNum uint32, priority, source, destination uint8, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := make([]byte, len(payload))
	copy(p, payload)
	m.messages = append(m.messages, writtenMessage{pgnNum, priority, source, destination, p})
	return nil
}

func (m *mockMessageBus) getMessages() []writtenMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]writtenMessage, len(m.messages))
	copy(out, m.messages)
	return out
}

var _ MessageWriter = (*mockMessageBus)(nil)

func TestClient_MessageWriterBusBypassesFraming(t *testing.T) {
	mb := &mockMessageBus{mockBus: mockBus{inbound: make(chan can.Frame, 64)}}

	c, err := NewClient(context.Background(),
		WithBus(mb),
		WithClaimTimeout(250*time.Millisecond),
	)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	// Protocol frames (the address claim) still go frame-by-frame.
	require.NotEmpty(t, mb.getWritten(), "address claim should use WriteFrame")

	// A single-frame PGN write becomes one whole message.
	heading := &pgn.VesselHeading{}
	if err := heading.SetHeadingValue(1.5708); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, c.Write(heading).Wait())

	// A fast-packet PGN write also becomes one whole message instead of
	// fast-packet fragments.
	require.NoError(t, c.Write(&pgn.ProductInformation{}).Wait())

	var headingMsgs, productMsgs int
	for _, m := range mb.getMessages() {
		switch m.pgn {
		case 127250:
			headingMsgs++
			assert.Equal(t, 8, len(m.payload))
			assert.Equal(t, uint8(255), m.dest)
		case 126996:
			productMsgs++
			assert.Greater(t, len(m.payload), 8, "fast-packet payload should be whole")
		}
	}
	assert.Equal(t, 1, headingMsgs, "one whole heading message")
	assert.Equal(t, 1, productMsgs, "one whole product-info message")

	// No fast-packet fragments for 126996 went through WriteFrame.
	for _, f := range mb.getWritten() {
		rawPGN := (f.ID & 0x3FFFF00) >> 8
		assert.NotEqual(t, uint32(126996), rawPGN, "fast PGN must not be fragmented into frames")
	}
}

func TestSnapshotOwnsEncodedBytesAndHeader(t *testing.T) {
	msg := &testWireMessage{pgn: 126720, info: pgn.MessageInfo{Priority: pgn.Priority(3), TargetId: pgn.Target(42)}, payload: []byte{1, 2}}
	snapshot, err := snapshotMessage(msg)
	require.NoError(t, err)
	msg.pgn = 123
	*msg.info.Priority = 7
	*msg.info.TargetId = 0
	msg.payload[0] = 0
	require.Equal(t, messageSnapshot{number: 126720, priority: 3, destination: 42, payload: []byte{1, 2}}, snapshot)
}
