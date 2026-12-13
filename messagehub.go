package n2k

import (
	"errors"

	"github.com/open-ships/n2k/pgn"
)

// ErrReceiveOverflow reports that a live Client subscriber could not keep up
// with bus traffic. Only that subscriber is closed.
var ErrReceiveOverflow = errors.New("n2k: receive buffer overflow")

type messageHub = hub[pgn.Message]
type messageSubscription = subscription[pgn.Message]

func newMessageHub(buffer int) *messageHub {
	return newHub(buffer, ErrReceiveOverflow, pgn.CloneMessage)
}
