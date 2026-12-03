package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// OneTime keeps values that are read once: whoever takes a value removes it,
// and of two readers at the same moment only one gets it. It is for what
// must not be used twice and has to be known to every replica: a ticket
// that opens one connection, a sign-in state, a one-time code.
//
//	tickets := auth.NewTickets(redis.NewOneTime(client, "events.tickets"), "events.stream", auth.DefaultTicketTTL)
//
// It has the methods of the auth battery's TicketStore. It needs Redis 6.2
// or later, for GETDEL.
type OneTime struct {
	client goredis.UniversalClient
	prefix string
}

// NewOneTime returns a store whose keys are stored as "<prefix>:<key>". It
// panics on an empty prefix, which is a wiring mistake.
func NewOneTime(client goredis.UniversalClient, prefix string) *OneTime {
	if prefix == "" {
		panic("redis: NewOneTime needs a prefix")
	}
	return &OneTime{client: client, prefix: prefix}
}

func (o *OneTime) key(key string) string { return o.prefix + ":" + key }

// Put stores value under key for ttl, replacing what was there. A ttl that
// is not positive is an error: a value that never expires and is never
// taken would stay forever.
func (o *OneTime) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("redis: put %s: the ttl must be positive, got %s", o.key(key), ttl)
	}
	if err := o.client.Set(ctx, o.key(key), value, ttl).Err(); err != nil {
		return fmt.Errorf("redis: put %s: %w", o.key(key), err)
	}
	return nil
}

// Take returns the value under key and removes it, in one step on the
// server. found is false for a key that is unknown, expired or already
// taken.
func (o *OneTime) Take(ctx context.Context, key string) (value []byte, found bool, err error) {
	value, err = o.client.GetDel(ctx, o.key(key)).Bytes()
	switch {
	case errors.Is(err, goredis.Nil):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("redis: take %s: %w", o.key(key), err)
	}
	return value, true, nil
}
