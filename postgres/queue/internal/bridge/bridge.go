// Package bridge is how queuetest reaches what package queue does not
// export, without queue growing an exported method that only tests call.
package bridge

import "context"

// Run is what running one job came to.
type Run struct {
	// Ran is false when no job of the kind was waiting.
	Ran bool

	// HandlerErr is what the job's handler returned.
	HandlerErr error
}

// RunNext is set by package queue. worker is a *queue.Worker. It runs the
// next waiting job of kind; its error is that of claiming the job, not the
// handler's.
var RunNext func(ctx context.Context, worker any, kind string) (Run, error)
