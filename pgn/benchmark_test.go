package pgn

import (
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

func BenchmarkDecodePayload(b *testing.B) {
	b.Run("VesselHeading", func(b *testing.B) {
		benchmarkDecode(b, 127250, []byte{1, 0x34, 0x12, 0, 0, 0, 0, 0xfc})
	})
	b.Run("H5000Table", func(b *testing.B) {
		data, err := os.ReadFile("../testdata/h5000-tables.raw")
		if err != nil {
			b.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			columns := strings.SplitN(strings.TrimSpace(line), ",", 7)
			wire, err := hex.DecodeString(strings.ReplaceAll(columns[6], ",", ""))
			if err != nil {
				b.Fatal(err)
			}
			if wire[5] == 11 {
				benchmarkDecode(b, 130822, wire)
				return
			}
		}
		b.Fatal("missing H5000 table 11")
	})
}

func benchmarkDecode(b *testing.B, number uint32, payload []byte) {
	info := MessageInfo{PGN: number, Priority: Priority(2)}
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		if _, err := DecodePayload(info, payload); err != nil {
			b.Fatal(err)
		}
	}
}
