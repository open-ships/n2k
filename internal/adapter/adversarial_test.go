package adapter

import (
	"testing"
	"time"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/internal/decoder"
	"github.com/open-ships/n2k/internal/framer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFastPacketOwnsFrameBytes(t *testing.T) {
	m := NewMultiBuilder()
	info := NewPacketInfo(&can.Frame{ID: framer.BuildCANID(130820, 1, 10, 255), Length: 8})
	frameZero := []byte{0x20, 8, 1, 2, 3, 4, 5, 6}
	p := decoder.NewPacket(info, frameZero)
	m.Add(&p)

	for i := range frameZero {
		frameZero[i] = 0xEE
	}
	last := decoder.NewPacket(info, []byte{0x21, 7, 8})
	m.Add(&last)
	require.True(t, last.Complete)
	assert.Equal(t, []byte{1, 2, 3, 4, 5, 6, 7, 8}, last.Data)
}

func TestFastPacketSessionsAreIsolatedByNetwork(t *testing.T) {
	m := NewMultiBuilder()
	base := NewPacketInfo(&can.Frame{ID: framer.BuildCANID(130820, 1, 10, 255), Length: 8})
	infoA, infoB := base, base
	infoA.NetworkID = "can0"
	infoB.NetworkID = "can1"

	a0 := decoder.NewPacket(infoA, []byte{0x20, 8, 1, 2, 3, 4, 5, 6})
	b0 := decoder.NewPacket(infoB, []byte{0x20, 8, 11, 12, 13, 14, 15, 16})
	m.Add(&a0)
	m.Add(&b0)
	a1 := decoder.NewPacket(infoA, []byte{0x21, 7, 8})
	b1 := decoder.NewPacket(infoB, []byte{0x21, 17, 18})
	m.Add(&a1)
	m.Add(&b1)

	require.True(t, a1.Complete)
	require.True(t, b1.Complete)
	assert.Equal(t, []byte{1, 2, 3, 4, 5, 6, 7, 8}, a1.Data)
	assert.Equal(t, []byte{11, 12, 13, 14, 15, 16, 17, 18}, b1.Data)
}

func TestMultiBuilderEvictsExpiredAndCapsState(t *testing.T) {
	m := NewMultiBuilder()
	now := time.Unix(100, 0)
	m.now = func() time.Time { return now }
	m.ttl = time.Second
	m.maxActive = 2
	addStart := func(source uint8) {
		info := NewPacketInfo(&can.Frame{ID: framer.BuildCANID(130820, 1, source, 255), Length: 8})
		p := decoder.NewPacket(info, []byte{0, 8, 1, 2, 3, 4, 5, 6})
		m.Add(&p)
	}

	addStart(1)
	addStart(2)
	addStart(3)
	assert.Equal(t, 2, activeFastPacketSequences(m))

	now = now.Add(time.Second)
	addStart(4)
	assert.Equal(t, 1, activeFastPacketSequences(m))
}

func activeFastPacketSequences(m *MultiBuilder) int {
	return len(m.sequences)
}

func FuzzCANAdapter(f *testing.F) {
	f.Add(uint32(0x09F20183), byte(8), []byte{0x60, 0x20})
	f.Add(uint32(0x09F20D00), byte(8), []byte{})
	f.Add(framer.BuildCANID(126998, 6, 42, 255), byte(8), []byte{
		0, 15, 1, 2, 3, 4, 5, 6, 2, 14, 15, 0xff, 0xff, 0xff, 0xff, 0xff, 1, 7, 8, 9, 10, 11, 12, 13,
	})
	f.Fuzz(func(t *testing.T, id uint32, length byte, input []byte) {
		a := NewCANAdapter()
		a.SetOutput(&mockHandler{})
		// Exercise continuations as well as isolated frame-zero validation.
		for range MaxFrameNum + 1 {
			frame := can.Frame{ID: id, Length: length}
			copy(frame.Data[:], input)
			a.HandleMessage(&frame)
			if len(input) <= 8 {
				break
			}
			input = input[8:]
		}
		assert.LessOrEqual(t, activeFastPacketSequences(a.multi), defaultMaxFastPacketState)
	})
}

func TestFastPacketEveryLength(t *testing.T) {
	id := framer.BuildCANID(130820, 1, 10, 255)
	start := time.Unix(20, 0)
	for size := 1; size <= 223; size++ {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i)
		}
		frames := framer.FrameFastPacket(id, payload, 7)
		// Use a short final frame and reverse all the continuations.
		last := len(frames) - 1
		frames[last].Length = uint8(8 - (6 + last*7 - size))
		m := NewMultiBuilder()
		var packet decoder.Packet
		for i := range frames {
			index := 0
			if i > 0 {
				index = len(frames) - i
			}
			f := &frames[index]
			info := NewPacketInfoAt(f, start.Add(time.Duration(i)*time.Millisecond))
			packet = decoder.NewPacket(info, f.Data[:f.Length])
			m.Add(&packet)
			require.Empty(t, packet.ParseErrors, "size %d, frame %d", size, index)
			require.Equal(t, i == last, packet.Complete, "size %d, frame %d", size, index)
			clear(f.Data[:])
			*info.Priority = 7
		}
		require.Equal(t, payload, packet.Data, "size %d", size)
		require.Equal(t, start, packet.Info.Timestamp)
		require.Equal(t, uint8(1), *packet.Info.Priority)
		require.Empty(t, m.sequences)
	}
}

func TestFastPacketRejectsShortFragments(t *testing.T) {
	for _, short := range []int{0, 1, 2} {
		m := NewMultiBuilder()
		frames := framer.FrameFastPacket(framer.BuildCANID(130820, 1, 10, 255), make([]byte, 15), 0)
		frames[short].Length = 7
		if short == 2 {
			frames[short].Length = 2
		}
		for i, f := range frames {
			p := decoder.NewPacket(NewPacketInfo(&f), f.Data[:f.Length])
			m.Add(&p)
			if i == short {
				require.NotEmpty(t, p.ParseErrors)
			}
			require.False(t, p.Complete, "short frame %d", short)
		}
		require.Empty(t, m.sequences)
	}
}

func TestFastPacketReplacementExpires(t *testing.T) {
	now := time.Unix(1, 0)
	m := NewMultiBuilder()
	m.now = func() time.Time { return now }
	info := NewPacketInfo(&can.Frame{ID: framer.BuildCANID(130820, 1, 10, 255)})
	add := func(data []byte) bool {
		p := decoder.NewPacket(info, data)
		m.Add(&p)
		return p.Complete
	}
	first := []byte{0, 8, 1, 2, 3, 4, 5, 6}
	require.False(t, add(first))
	now = now.Add(m.ttl / 2)
	require.False(t, add(first))
	now = now.Add(m.ttl)
	require.False(t, add([]byte{1, 7, 8}))
	require.Empty(t, m.sequences)
}
