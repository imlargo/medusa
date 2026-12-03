package queue

import (
	"reflect"
	"time"
)

// Defaults is how the jobs of one kind run unless an enqueue or a handler
// option says otherwise. A zero field leaves the queue's own default.
type Defaults struct {
	// Queue is the queue the jobs go to, [DefaultQueue] when empty. In
	// overrides it.
	Queue string

	// MaxAttempts is how many times a job runs before it is failed,
	// [DefaultMaxAttempts] when zero. Use 1 for work that must never
	// repeat. The option MaxAttempts overrides it.
	MaxAttempts int

	// Timeout cancels the handler's context after this long, and never when
	// zero. The handler option Timeout overrides it.
	Timeout time.Duration
}

// Defaulter is implemented by a payload type to declare the [Defaults] of
// its kind once, next to the type, instead of at every enqueue:
//
//	type Export struct {
//	    ReportID int64 `json:"report_id"`
//	}
//
//	// An export bills the customer: it runs once, and fails rather than repeat.
//	func (Export) JobDefaults() queue.Defaults {
//	    return queue.Defaults{MaxAttempts: 1, Timeout: 10 * time.Minute}
//	}
//
// Every enqueue of that payload uses them, whichever process it runs in and
// whether or not it registers handlers, and so do [Worker.Schedule] and
// [Worker.Periodic]. [Register] reads the Timeout when the handler is
// registered.
//
// JobDefaults is called on a zero value of the type, so what it returns
// cannot depend on the payload's fields.
type Defaulter interface {
	JobDefaults() Defaults
}

// defaultsOf returns the defaults a payload type declares, if any. It takes
// the type and not the value because Register has no value, and a nil
// pointer payload must not be called.
func defaultsOf(payload reflect.Type) Defaults {
	if payload == nil {
		return Defaults{}
	}
	if payload.Kind() == reflect.Pointer {
		payload = payload.Elem()
	}
	// A pointer to a fresh value has the methods of both receivers.
	if declared, ok := reflect.New(payload).Interface().(Defaulter); ok {
		return declared.JobDefaults()
	}
	return Defaults{}
}
