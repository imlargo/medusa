package queue

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// charge is work that must never repeat, in a queue of its own.
type charge struct {
	OrderID int `json:"order_id"`
}

func (charge) JobDefaults() Defaults {
	return Defaults{Queue: "billing", MaxAttempts: 1}
}

// export declares its defaults on the pointer, as a type with other pointer
// methods would.
type export struct{}

func (*export) JobDefaults() Defaults {
	return Defaults{MaxAttempts: 5, Timeout: 50 * time.Millisecond}
}

type broken struct{}

func (broken) JobDefaults() Defaults { return Defaults{MaxAttempts: -1} }

func TestDefaultsOfAPayloadType(t *testing.T) {
	t.Parallel()

	var missing *charge
	tests := []struct {
		name    string
		payload any
		want    Defaults
	}{
		{"a value", charge{OrderID: 7}, Defaults{Queue: "billing", MaxAttempts: 1}},
		{"a pointer", &charge{}, Defaults{Queue: "billing", MaxAttempts: 1}},
		{"a nil pointer", missing, Defaults{Queue: "billing", MaxAttempts: 1}},
		{"a value whose pointer declares them", export{}, Defaults{MaxAttempts: 5, Timeout: 50 * time.Millisecond}},
		{"a type that declares none", receipt{}, Defaults{}},
		{"no payload", nil, Defaults{}},
		{"a map", map[string]int{"a": 1}, Defaults{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := defaultsOf(reflect.TypeOf(tt.payload)); got != tt.want {
				t.Errorf("defaultsOf(%T) = %+v, want %+v", tt.payload, got, tt.want)
			}
		})
	}
}

func readQueueAndAttempts(t *testing.T, pool *pgxpool.Pool, id int64) (queue string, maxAttempts int) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "SELECT queue, max_attempts FROM medusa_jobs WHERE id = $1", id).Scan(&queue, &maxAttempts); err != nil {
		t.Fatalf("read job %d: %v", id, err)
	}
	return queue, maxAttempts
}

// A kind that must never repeat cannot depend on every caller remembering
// MaxAttempts(1): its payload type says it once, and an enqueue from a
// process that registers no handlers, like this one, still obeys.
func TestAnEnqueueUsesWhatThePayloadTypeDeclares(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	tests := []struct {
		name         string
		payload      any
		opts         []EnqueueOption
		wantQueue    string
		wantAttempts int
	}{
		{"declared", charge{OrderID: 7}, nil, "billing", 1},
		{"declared, through a pointer", &charge{OrderID: 7}, nil, "billing", 1},
		{"an option overrides the attempts", charge{}, []EnqueueOption{MaxAttempts(4)}, "billing", 4},
		{"an option overrides the queue", charge{}, []EnqueueOption{In("urgent")}, "urgent", 1},
		{"a field left at zero keeps the queue's default", export{}, nil, DefaultQueue, 5},
		{"nothing declared", receipt{OrderID: 7}, nil, DefaultQueue, DefaultMaxAttempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, _, err := c.Enqueue(ctx, "any.kind", tt.payload, tt.opts...)
			if err != nil {
				t.Fatalf("Enqueue() = %v", err)
			}
			queue, attempts := readQueueAndAttempts(t, pool, id)
			if queue != tt.wantQueue || attempts != tt.wantAttempts {
				t.Errorf("job in %q with %d attempts, want %q and %d", queue, attempts, tt.wantQueue, tt.wantAttempts)
			}
		})
	}

	if _, _, err := c.Enqueue(ctx, "any.kind", broken{}); err == nil {
		t.Error("Enqueue() with declared attempts of -1 = nil, want an error")
	}
}

// The clock enqueues through the same path, so a scheduled kind obeys too.
func TestAPeriodicJobUsesWhatThePayloadTypeDeclares(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	// It serves no queue the job goes to: the job stays to be read.
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Periodic("charge.sweep", time.Second, charge{})
	startWorker(t, w)

	var id int64
	eventually(t, "a slot to be enqueued", func() bool {
		return pool.QueryRow(t.Context(), "SELECT id FROM medusa_jobs WHERE kind = 'charge.sweep' LIMIT 1").Scan(&id) == nil
	})
	if queue, attempts := readQueueAndAttempts(t, pool, id); queue != "billing" || attempts != 1 {
		t.Errorf("job in %q with %d attempts, want billing and 1", queue, attempts)
	}
}

func TestAHandlerRunsUnderTheTimeoutThePayloadTypeDeclares(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	// The handler reports how its context ended: by the declared timeout,
	// or, with the timeout overridden to none, not within the wait below.
	ended := make(chan error, 2)
	wait := func(ctx context.Context, _ export) error {
		select {
		case <-ctx.Done():
			ended <- context.Cause(ctx)
		case <-time.After(2 * time.Second):
			ended <- nil
		}
		return nil
	}

	w := fastWorker(c, Queues{DefaultQueue: 2})
	Register(w, "export.declared", wait)
	Register(w, "export.overridden", wait, Timeout(0))
	startWorker(t, w)

	if _, _, err := c.Enqueue(t.Context(), "export.declared", export{}); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the handler's context ended with %v, want the declared timeout", err)
	}

	if _, _, err := c.Enqueue(t.Context(), "export.overridden", export{}); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Errorf("the handler's context ended with %v, want it to outlive the declared timeout: the option removed it", err)
	}
}
