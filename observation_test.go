package n2k

import (
	"context"
	"testing"
	"time"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/pgn"
	"github.com/open-ships/n2k/raw"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplayObservationPreservesMessageInfo(t *testing.T) {
	frame := vesselHeadingFrame(t)
	timestamp := time.Unix(1_720_000_000, 123_000_000)
	observation := Observation{
		Kind:                  ObservationFrame,
		Timestamp:             timestamp,
		ReceivedAt:            timestamp.Add(time.Second),
		TransportTimestamp:    17*time.Hour + 33*time.Minute,
		HasTransportTimestamp: true,
		AdapterID:             "capture:test",
		NetworkID:             "can7",
		Direction:             DirectionReceived,
		Frame:                 &frame,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for message, err := range Receive(ctx, ReplayObservations([]Observation{observation})) {
		require.NoError(t, err)
		carrier, ok := message.(infoCarrier)
		require.True(t, ok)
		info := carrier.MessageInfo()
		assert.Equal(t, timestamp, info.Timestamp)
		assert.Equal(t, observation.ReceivedAt, info.ReceivedAt)
		assert.Equal(t, observation.TransportTimestamp, info.TransportTimestamp)
		assert.True(t, info.HasTransportTimestamp)
		assert.Equal(t, "capture:test", info.AdapterID)
		assert.Equal(t, "can7", info.NetworkID)
		assert.Equal(t, raw.DirectionReceived, info.Direction)
		return
	}
	t.Fatal("expected a decoded message")
}

func TestObservationHubClonesAndFailsOnlySlowSubscriber(t *testing.T) {
	hub := newObservationHub(1)
	fast := hub.subscribe()
	slow := hub.subscribe()
	frame := can.Frame{ID: 1, Length: 1, Data: [8]byte{7}}
	first := frameObservation(frame, "test", "can0", raw.DirectionReceived)
	hub.publish(first)
	got := <-fast.ch
	got.Frame.Data[0] = 99
	assert.Equal(t, byte(7), first.Frame.Data[0])

	hub.publish(first)
	hub.publish(first)
	assert.ErrorIs(t, slow.terminalError(), ErrObservationOverflow)
	assert.Equal(t, 0, hub.subscriberCount())
}

func TestPipelineRetainedMessagesOwnBorrowedInput(t *testing.T) {
	for _, number := range []uint32{127250, 999999} {
		var got pgn.Message
		p, err := newReadPipeline(t.Context(), config{includeUnknown: true}, func(msg pgn.Message) { got = msg })
		require.NoError(t, err)
		o := raw.Observation{Kind: raw.KindMessage, PGN: number, Destination: pgn.Target(42), Payload: []byte{1, 2, 3, 4, 5, 6, 7, 0xfc}}
		p.HandleObservation(o)
		*o.Destination = 0
		o.Payload[0] = 99
		require.NotNil(t, got)
		require.Equal(t, uint8(42), *got.(infoCarrier).MessageInfo().TargetId)
		if number == 127250 {
			wire, err := pgn.EncodeMessage(got)
			require.NoError(t, err)
			require.Equal(t, byte(1), wire[0])
		} else {
			require.Equal(t, byte(1), got.(*pgn.UnknownPGN).Data[0])
		}
	}
}

func TestAssembledObservationOwnership(t *testing.T) {
	h := newObservationHub(2)
	a, b := h.subscribe(), h.subscribe()
	defer a.unsubscribe()
	defer b.unsubscribe()
	var decoded pgn.Message
	p, err := newReadPipeline(t.Context(), config{}, func(m pgn.Message) { decoded = m })
	require.NoError(t, err)
	p.setObservationOutput(h.publish)
	info := pgn.MessageInfo{PGN: 127250, TargetId: pgn.Target(42)}
	data := []byte{1, 2, 3, 4, 5, 6, 7, 0xfc}
	p.InjectAssembled(info, data)
	require.Len(t, a.ch, 1)
	require.Len(t, b.ch, 1)
	first, second := <-a.ch, <-b.ch
	data[0], *info.TargetId = 11, 12
	require.Equal(t, byte(1), first.Payload[0])
	require.Equal(t, uint8(42), *first.Destination)
	first.Payload[0], *first.Destination = 21, 22
	require.Equal(t, byte(1), second.Payload[0])
	require.Equal(t, uint8(42), *second.Destination)
	wire, err := pgn.EncodeMessage(decoded)
	require.NoError(t, err)
	require.Equal(t, byte(1), wire[0])
	require.Equal(t, uint8(42), *decoded.(*pgn.VesselHeading).Info.TargetId)
}
