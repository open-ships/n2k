package n2k

import (
	"errors"

	"github.com/open-ships/n2k/raw"
)

// ErrObservationOverflow reports that an observation or diagnostic subscriber
// could not keep up, including loss from the retained startup backlog.
var ErrObservationOverflow = errors.New("n2k: observation buffer overflow")

type observationHub = hub[raw.Observation]
type actisenseDiagnosticHub = hub[ActisenseDiagnostic]

func newObservationHub(buffer int) *observationHub {
	return newHub(buffer, ErrObservationOverflow, func(o raw.Observation) (raw.Observation, error) { return o.Clone(), nil })
}

func newActisenseDiagnosticHub(buffer int) *actisenseDiagnosticHub {
	return newHub(buffer, ErrObservationOverflow, func(d ActisenseDiagnostic) (ActisenseDiagnostic, error) { return d.Clone(), nil })
}
