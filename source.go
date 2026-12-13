package n2k

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/internal/canbus"
	"github.com/open-ships/n2k/raw"
)

type source interface {
	run(ctx context.Context, log *slog.Logger, handler func(raw.Observation)) error
}

// closeSourceOnCancel interrupts reads and joins the cancellation callback
// before the source returns, so Scanner.Close also waits for descriptor cleanup.
func closeSourceOnCancel(ctx context.Context, resource io.Closer) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = resource.Close()
	})
	return func() {
		if stop() {
			_ = resource.Close()
		} else {
			<-done
		}
	}
}

// busBacked is implemented by sources that are backed by real hardware and
// can be opened as a read/write Bus (not just a frame replay).
type busBacked interface {
	newBus(log *slog.Logger) Bus
}

type socketCANSource struct {
	iface string
}

func (s *socketCANSource) run(ctx context.Context, log *slog.Logger, handler func(raw.Observation)) error {
	return canbus.RunSocketCAN(ctx, log, s.iface, func(frame can.Frame) {
		handler(frameObservation(frame, "socketcan:"+s.iface, s.iface, raw.DirectionReceived))
	})
}

func (s *socketCANSource) newBus(log *slog.Logger) Bus { return canbus.NewSocketCAN(log, s.iface) }

type usbCANSource struct {
	port string
}

func (s *usbCANSource) run(ctx context.Context, log *slog.Logger, handler func(raw.Observation)) error {
	return canbus.RunUSBCAN(ctx, log, s.port, func(frame can.Frame) {
		handler(frameObservation(frame, "usbcan:"+s.port, s.port, raw.DirectionReceived))
	})
}

func (s *usbCANSource) newBus(log *slog.Logger) Bus { return canbus.NewUSBCAN(log, s.port) }

// Keep the option's timestamp and an owned frame together. The larger
// observation is needed only when the source is actually read.
type replayFrame struct {
	frame     can.Frame
	timestamp time.Time
}

func newFrameReplay(frames []can.Frame) *replaySource {
	copied := make([]replayFrame, len(frames))
	for i, frame := range frames {
		copied[i] = replayFrame{frame: frame, timestamp: time.Now()}
	}
	return &replaySource{frames: copied}
}

type replaySource struct {
	frames       []replayFrame
	observations []raw.Observation
}

func (s *replaySource) run(ctx context.Context, log *slog.Logger, handler func(raw.Observation)) error {
	for _, item := range s.frames {
		if err := ctx.Err(); err != nil {
			return err
		}
		handler(frameObservationAt(item.frame, "replay", "replay", raw.DirectionReceived, item.timestamp))
	}
	for _, observation := range s.observations {
		if err := ctx.Err(); err != nil {
			return err
		}
		handler(observation.Clone())
	}
	return nil
}

func runSources(ctx context.Context, log *slog.Logger, sources []source, handler func(raw.Observation)) error {
	if len(sources) == 1 {
		return sources[0].run(ctx, log, handler)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	safeHandler := func(observation raw.Observation) {
		mu.Lock()
		defer mu.Unlock()
		handler(observation)
	}

	for _, src := range sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := src.run(ctx, log, safeHandler); err != nil {
				cancel(err)
			}
		}()
	}

	wg.Wait()
	return context.Cause(ctx)
}
