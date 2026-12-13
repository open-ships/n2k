package n2k

import "sync"

const defaultReceiveBuffer = 64

// A hub never waits for a reader. Each subscriber owns its values. With no
// subscribers, a ring retains the latest values for the next subscriber.
type hub[T any] struct {
	mu          sync.Mutex
	buffer      int
	overflow    error
	clone       func(T) (T, error)
	subscribers map[*subscription[T]]struct{}
	backlog     []T
	head        int
	missed      bool
	closed      bool
	terminalErr error
}

type subscription[T any] struct {
	hub *hub[T]
	ch  chan T
	err error // protected by hub.mu, as are sends and channel closure
}

func newHub[T any](buffer int, overflow error, clone func(T) (T, error)) *hub[T] {
	if buffer <= 0 {
		buffer = defaultReceiveBuffer
	}
	return &hub[T]{buffer: buffer, overflow: overflow, clone: clone, subscribers: make(map[*subscription[T]]struct{})}
}

func (h *hub[T]) publish(value T) {
	if any(value) == nil {
		return
	}
	owned, err := h.clone(value)
	if err != nil {
		h.close(err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	if len(h.subscribers) == 0 {
		if len(h.backlog) < h.buffer {
			h.backlog = append(h.backlog, owned)
		} else {
			h.backlog[h.head] = owned
			h.head = (h.head + 1) % h.buffer
			h.missed = true
		}
		return
	}
	// Once sent, a value can be mutated immediately. Always clone from the
	// publisher's original, never from a copy delivered to another subscriber.
	sent := false
	for sub := range h.subscribers {
		if sent {
			owned, err = h.clone(value)
			if err != nil {
				sub.finishLocked(err)
				continue
			}
		}
		select {
		case sub.ch <- owned:
			sent = true
		default:
			sub.finishLocked(h.overflow)
		}
	}
}

func (h *hub[T]) subscribe() *subscription[T] {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := &subscription[T]{hub: h, ch: make(chan T, h.buffer)}
	for i := range h.backlog {
		sub.ch <- h.backlog[(h.head+i)%len(h.backlog)]
	}
	h.backlog = nil
	h.head = 0
	switch {
	case h.missed:
		h.missed = false
		sub.finishLocked(h.overflow)
	case h.closed:
		sub.finishLocked(h.terminalErr)
	default:
		h.subscribers[sub] = struct{}{}
	}
	return sub
}

func (h *hub[T]) close(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed, h.terminalErr = true, err
	for sub := range h.subscribers {
		sub.finishLocked(err)
	}
}

func (h *hub[T]) subscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subscribers)
}

func (s *subscription[T]) finishLocked(err error) {
	delete(s.hub.subscribers, s)
	s.err = err
	close(s.ch)
}

func (s *subscription[T]) unsubscribe() {
	if s == nil || s.hub == nil {
		return
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	if _, ok := s.hub.subscribers[s]; ok {
		s.finishLocked(nil)
	}
}

func (s *subscription[T]) terminalError() error {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	return s.err
}
