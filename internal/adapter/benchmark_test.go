package adapter

import (
	"strconv"
	"testing"

	"github.com/open-ships/n2k/internal/decoder"
	"github.com/open-ships/n2k/internal/framer"
)

type benchmarkReceiver struct{ size int }

func (r *benchmarkReceiver) Decode(p decoder.Packet) { r.size = len(p.Data) }

func BenchmarkFastPacket(b *testing.B) {
	for _, size := range []int{134, 223} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			frames := framer.FrameFastPacket(framer.BuildCANID(126996, 6, 42, 255), make([]byte, size), 0)
			info := NewPacketInfo(&frames[0])
			adapter := NewCANAdapter()
			receiver := &benchmarkReceiver{}
			adapter.SetOutput(receiver)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				receiver.size = 0
				for i := range frames {
					adapter.HandleMessageWithInfo(&frames[i], info)
				}
				if receiver.size != size {
					b.Fatalf("assembled %d bytes, want %d", receiver.size, size)
				}
			}
		})
	}
}
