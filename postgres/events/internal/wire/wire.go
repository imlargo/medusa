// Package wire is the form an event travels in, shared by package events and
// its test helpers so the two cannot drift apart.
package wire

import (
	"encoding/json"
	"time"
)

// DispatchKind is the kind of the job a published event is. Its handler
// turns it into one job per subscriber.
const DispatchKind = "medusa.event"

// Envelope is an event as it travels in a job's payload.
type Envelope struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	PublishedAt time.Time       `json:"published_at"`
	Data        json.RawMessage `json:"data"`
}
