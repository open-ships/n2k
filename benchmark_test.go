package n2k

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/internal/candump"
	"github.com/open-ships/n2k/pgn"
	"github.com/open-ships/n2k/raw"
)

func benchmarkHeading(b *testing.B) pgn.Message {
	msg, err := pgn.DecodePayload(pgn.MessageInfo{PGN: 127250, Priority: pgn.Priority(2)}, []byte{1, 0x34, 0x12, 0, 0, 0, 0, 0xfc})
	if err != nil {
		b.Fatal(err)
	}
	return msg
}

// Parse once to isolate frame handling, assembly, decoding and filtering
// from disk access and text parsing.
func BenchmarkReadPipeline(b *testing.B) {
	data, err := os.ReadFile("testdata/sample.log")
	if err != nil {
		b.Fatal(err)
	}
	var observations []raw.Observation
	for line := range strings.Lines(string(data)) {
		record, ok := candump.ParseRecord(line)
		if !ok {
			b.Fatalf("bad sample frame: %s", line)
		}
		observations = append(observations, raw.Observation{
			Kind: raw.KindFrame, Frame: &record.Frame, NetworkID: record.Network,
			Timestamp: record.Timestamp, ReceivedAt: record.Timestamp, Direction: raw.DirectionReceived,
		})
	}
	for _, tc := range []struct{ name, expr string }{
		{"All", ""}, {"Metadata", "pgn == 127250"}, {"Fields", "pgn == 127250 && msg.Heading >= 0"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var count int
			p, err := newReadPipeline(b.Context(), config{filterExpr: tc.expr}, func(pgn.Message) { count++ })
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				count = 0
				for _, o := range observations {
					p.HandleObservation(o)
				}
			}
			if count == 0 {
				b.Fatal("pipeline emitted no messages")
			}
			b.ReportMetric(float64(len(observations)), "frames/op")
			b.ReportMetric(float64(count), "messages/op")
		})
	}
}

func BenchmarkReplaySetup100K(b *testing.B) {
	frames := make([]can.Frame, 100000)
	b.ReportAllocs()
	for b.Loop() {
		cfg := config{}
		Replay(frames).apply(&cfg)
	}
}

func BenchmarkFilteredReplayScanner(b *testing.B) {
	c, err := NewClient(b.Context(), Replay([]can.Frame{{ID: 0x09F11201, Length: 8}}), Filter("pgn == 127250 && msg.Heading == 0"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	b.ReportAllocs()
	for b.Loop() {
		s := c.Scanner()
		if !s.Next() || s.Next() || s.Err() != nil {
			b.Fatalf("expected one heading, scanner error: %v", s.Err())
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMessageFanOut(b *testing.B) {
	for _, n := range []int{1, 8} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			h := newMessageHub(1)
			subs := make([]*messageSubscription, n)
			for i := range subs {
				subs[i] = h.subscribe()
			}
			msg := benchmarkHeading(b)
			b.ReportAllocs()
			for b.Loop() {
				h.publish(msg)
				for _, sub := range subs {
					<-sub.ch
				}
			}
		})
	}
}

func BenchmarkObservationBacklog(b *testing.B) {
	for _, n := range []int{64, 4096} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			h := newObservationHub(n)
			o := frameObservation(can.Frame{ID: 0x09F11201, Length: 8}, "bench", "can0", raw.DirectionReceived)
			for range n {
				h.publish(o)
			}
			b.ReportAllocs()
			for b.Loop() {
				h.publish(o)
			}
		})
	}
}

func BenchmarkWrite(b *testing.B) {
	msg := benchmarkHeading(b)
	b.Run("Snapshot", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := snapshotMessage(msg); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Replay", func(b *testing.B) {
		c, err := NewClient(b.Context(), Replay(nil))
		if err != nil {
			b.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		b.ReportAllocs()
		for b.Loop() {
			if err := c.Write(msg).Wait(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
