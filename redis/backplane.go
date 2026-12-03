package redis

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Backplane is what the websocket hubs of several replicas share: who holds
// the connection of a key, and a channel to each replica. It has the
// methods of the ws battery's Backplane. A holder is a string the hub makes
// up for one connection: it is stored and compared, never read.
//
//	hub := ws.NewHub(logger, ws.WithBackplane(redis.NewBackplane(client, "sockets")))
//
// A claim is a key with an expiry, so the connections of a replica that
// died stop being listed by themselves. Messages travel by Redis pub/sub:
// one published while its replica is not subscribed is lost, and the hub
// that sent it gives up after its deadline. It needs Redis 6.2 or later,
// for SET with GET.
type Backplane struct {
	client goredis.UniversalClient
	prefix string
}

// NewBackplane returns a backplane whose keys and channels start with
// prefix. Hubs reach each other only when they share the prefix. It panics
// on an empty prefix, which is a wiring mistake.
func NewBackplane(client goredis.UniversalClient, prefix string) *Backplane {
	if prefix == "" {
		panic("redis: NewBackplane needs a prefix")
	}
	return &Backplane{client: client, prefix: prefix}
}

func (b *Backplane) claim(key string) string       { return b.prefix + ":conn:" + key }
func (b *Backplane) channel(replica string) string { return b.prefix + ":replica:" + replica }

// renewClaim keeps a claim for its holder and takes a key nobody holds. It
// answers 0 when another holder has the key.
var renewClaim = goredis.NewScript(`
local holder = redis.call('GET', KEYS[1])
if holder == false or holder == ARGV[1] then
	redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
	return 1
end
return 0
`)

// releaseClaim removes a claim only if it is still its holder's.
var releaseClaim = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

// Claim records that holder holds the connection of key for ttl, whoever
// held it before, and returns that previous holder, or "".
func (b *Backplane) Claim(ctx context.Context, key, holder string, ttl time.Duration) (previous string, err error) {
	if ttl <= 0 {
		return "", fmt.Errorf("redis: claim %s: the ttl must be positive, got %s", b.claim(key), ttl)
	}
	previous, err = b.client.SetArgs(ctx, b.claim(key), holder, goredis.SetArgs{TTL: ttl, Get: true}).Result()
	switch {
	case errors.Is(err, goredis.Nil):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("redis: claim %s: %w", b.claim(key), err)
	}
	return previous, nil
}

// Renew extends the claim of holder on key by ttl, and takes the key when
// nobody holds it. held is false when another holder does.
func (b *Backplane) Renew(ctx context.Context, key, holder string, ttl time.Duration) (held bool, err error) {
	if ttl <= 0 {
		return false, fmt.Errorf("redis: renew %s: the ttl must be positive, got %s", b.claim(key), ttl)
	}
	kept, err := renewClaim.Run(ctx, b.client, []string{b.claim(key)}, holder, ttl.Milliseconds()).Int()
	if err != nil {
		return false, fmt.Errorf("redis: renew %s: %w", b.claim(key), err)
	}
	return kept == 1, nil
}

// Release removes the claim on key if holder still holds it.
func (b *Backplane) Release(ctx context.Context, key, holder string) error {
	if err := releaseClaim.Run(ctx, b.client, []string{b.claim(key)}, holder).Err(); err != nil {
		return fmt.Errorf("redis: release %s: %w", b.claim(key), err)
	}
	return nil
}

// Locate returns the holder of the connection of key.
func (b *Backplane) Locate(ctx context.Context, key string) (holder string, found bool, err error) {
	holder, err = b.client.Get(ctx, b.claim(key)).Result()
	switch {
	case errors.Is(err, goredis.Nil):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("redis: locate %s: %w", b.claim(key), err)
	}
	return holder, true, nil
}

// Publish sends payload to the channel of replica. Nothing is kept for a
// replica that is not subscribed at that moment.
func (b *Backplane) Publish(ctx context.Context, replica string, payload []byte) error {
	if err := b.client.Publish(ctx, b.channel(replica), payload).Err(); err != nil {
		return fmt.Errorf("redis: publish to %s: %w", b.channel(replica), err)
	}
	return nil
}

// Subscribe calls handle with each payload published to replica, one at a
// time, until stop is called. It returns once the server confirmed the
// subscription, which is all ctx bounds. A connection that drops is opened again; what was published
// meanwhile is lost.
func (b *Backplane) Subscribe(ctx context.Context, replica string, handle func(payload []byte)) (stop func(), err error) {
	pubsub := b.client.Subscribe(ctx, b.channel(replica))
	if _, err := pubsub.Receive(ctx); err != nil {
		_ = pubsub.Close()
		return nil, fmt.Errorf("redis: subscribe to %s: %w", b.channel(replica), err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Closed by pubsub.Close, in stop.
		for message := range pubsub.Channel() {
			handle([]byte(message.Payload))
		}
	}()

	return sync.OnceFunc(func() {
		_ = pubsub.Close()
		<-done
	}), nil
}
