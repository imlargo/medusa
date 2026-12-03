// Package backplane lets the websocket hubs of several replicas reach each
// other through Postgres, for a deployment that has no Redis:
//
//	plane := backplane.New(pool, logger, "sockets")
//	hub := ws.NewHub(logger, ws.WithBackplane(plane))
//
// It has the methods of the ws battery's Backplane and does not import it.
// Who holds each connection is a row with an expiry in medusa_ws_claims,
// and a message to a replica is a notification (LISTEN/NOTIFY) on that
// replica's channel. [Install] creates the tables, next to the
// application's migrations.
//
// # When to choose it
//
// The redis battery's Backplane is the one to use where there is a Redis.
// This one costs the database a write per open socket at every renewal of
// its claim (a few a minute with the hub's defaults), and one
// connection per replica beside the pool, to listen. Every message between
// replicas is a commit that notifies, and Postgres lets those through one at
// a time on the whole server: their rate is bounded by how long a commit
// takes, and they share that bound with the job queue's enqueues. It suits
// hundreds of sockets and tens of messages a second, not more.
//
// Listening does not work through PgBouncer in transaction mode: a replica
// would hear nothing, and every command to a socket on another replica
// would time out. Give [WithConnect] a connection that dials the database
// itself.
//
// The backplane uses the pool, never the transaction a context carries: a
// claim and a message are about a socket, and stand whatever the request
// around them rolls back.
package backplane

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres"
)

//go:embed schema.sql
var schema string

// installLock serializes Install across the replicas of a deploy.
const installLock = "medusa_ws_install"

// Install creates the tables of the backplane. Every statement is
// idempotent: run it on every deploy, in the migration step.
func Install(ctx context.Context, conn postgres.Conn) error {
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", installLock); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		return fmt.Errorf("backplane: install schema: %w", err)
	}
	return nil
}

const (
	// purgeInterval is how often a subscribed backplane removes what ran out.
	purgeInterval = time.Minute

	// messageLife is how long a stored message waits for its replica. A
	// hub gives up on a request long before.
	messageLife = 5 * time.Minute

	// opTimeout bounds a statement the backplane runs for itself, and a
	// renewal: the hub renews with a context that has no deadline, and one
	// renewal that hangs would let every claim of the replica run out.
	opTimeout = 10 * time.Second

	// subscribeTimeout bounds how long Subscribe waits for the database
	// to listen, when its caller set no shorter time.
	subscribeTimeout = 30 * time.Second

	// A notification says how its message travels with its first byte.
	inline = 'i' // the message follows, in base64
	stored = 's' // the id of its row in medusa_ws_messages follows
)

// maxInline is the longest message that fits in a notification, after the
// byte that says how it travels and the base64 that makes it text.
var maxInline = base64.StdEncoding.DecodedLen(postgres.MaxNotifyPayload - 1)

// Backplane is what the websocket hubs of several replicas share: who holds
// the connection of a key, and a channel to each replica. A holder is a
// string the hub makes up for one connection: it is stored and compared,
// never read.
//
// A claim that ran out is nobody's, and is deleted within a minute by any
// replica that is subscribed. A message published while its replica is not
// listening is lost, and the hub that sent it gives up after its deadline.
type Backplane struct {
	pool    *pgxpool.Pool
	logger  *slog.Logger
	name    string
	connect func(ctx context.Context) (*pgx.Conn, error)
}

// Option configures a Backplane.
type Option func(*Backplane)

// WithConnect opens the connection a replica listens on with connect, in
// place of a new connection with the configuration of the pool. It is for a
// pool that goes through PgBouncer in transaction mode, where listening
// does not work: connect then dials the database itself.
func WithConnect(connect func(ctx context.Context) (*pgx.Conn, error)) Option {
	return func(b *Backplane) { b.connect = connect }
}

// New returns the backplane called name on the database of pool. Hubs reach
// each other only when they share the database and the name: two kinds of
// socket in one application, with keys of their own, take two names. A nil
// logger means slog.Default(). It panics on a nil pool and on an empty
// name, which are wiring mistakes.
func New(pool *pgxpool.Pool, logger *slog.Logger, name string, opts ...Option) *Backplane {
	if pool == nil {
		panic("backplane: New needs a pool")
	}
	if name == "" {
		panic("backplane: New needs a name")
	}
	if logger == nil {
		logger = slog.Default()
	}
	b := &Backplane{pool: pool, logger: logger, name: name}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// channel is where replica listens. A channel has at most 63 bytes, and a
// name and a replica can have more: it is their hash.
func (b *Backplane) channel(replica string) string {
	sum := sha256.Sum256([]byte(b.name + "\x00" + replica))
	return "medusa_ws_" + hex.EncodeToString(sum[:20])
}

// Claim records that holder holds the connection of key for ttl, whoever
// held it before, and returns that previous holder, or "".
func (b *Backplane) Claim(ctx context.Context, key, holder string, ttl time.Duration) (previous string, err error) {
	if ttl <= 0 {
		return "", fmt.Errorf("backplane: claim %s: the ttl must be positive, got %s", key, ttl)
	}
	// One statement: of two claims at the same moment the second waits for
	// the row of the first and reads its holder.
	err = b.pool.QueryRow(ctx, `
		INSERT INTO medusa_ws_claims AS c (backplane, key, holder, expires_at)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4::double precision))
		ON CONFLICT (backplane, key) DO UPDATE SET
		    previous   = CASE WHEN c.expires_at > now() THEN c.holder ELSE '' END,
		    holder     = EXCLUDED.holder,
		    expires_at = EXCLUDED.expires_at
		RETURNING previous`,
		b.name, key, holder, ttl.Seconds(),
	).Scan(&previous)
	if err != nil {
		return "", fmt.Errorf("backplane: claim %s: %w", key, err)
	}
	return previous, nil
}

// Renew extends the claim of holder on key by ttl, and takes the key when
// nobody holds it. held is false when another holder does.
func (b *Backplane) Renew(ctx context.Context, key, holder string, ttl time.Duration) (held bool, err error) {
	if ttl <= 0 {
		return false, fmt.Errorf("backplane: renew %s: the ttl must be positive, got %s", key, ttl)
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	tag, err := b.pool.Exec(ctx, `
		INSERT INTO medusa_ws_claims AS c (backplane, key, holder, expires_at)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4::double precision))
		ON CONFLICT (backplane, key) DO UPDATE SET
		    previous   = '',
		    holder     = EXCLUDED.holder,
		    expires_at = EXCLUDED.expires_at
		WHERE c.holder = EXCLUDED.holder OR c.expires_at <= now()`,
		b.name, key, holder, ttl.Seconds(),
	)
	if err != nil {
		return false, fmt.Errorf("backplane: renew %s: %w", key, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Release removes the claim on key if holder still holds it.
func (b *Backplane) Release(ctx context.Context, key, holder string) error {
	_, err := b.pool.Exec(ctx, `
		DELETE FROM medusa_ws_claims WHERE backplane = $1 AND key = $2 AND holder = $3`,
		b.name, key, holder,
	)
	if err != nil {
		return fmt.Errorf("backplane: release %s: %w", key, err)
	}
	return nil
}

// Locate returns the holder of the connection of key.
func (b *Backplane) Locate(ctx context.Context, key string) (holder string, found bool, err error) {
	err = b.pool.QueryRow(ctx, `
		SELECT holder FROM medusa_ws_claims
		WHERE backplane = $1 AND key = $2 AND expires_at > now()`,
		b.name, key,
	).Scan(&holder)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("backplane: locate %s: %w", key, err)
	}
	return holder, true, nil
}

// Publish sends payload to the channel of replica. Nothing is kept for a
// replica that is not listening at that moment. A payload too long for a
// notification is stored, and the notification says where.
func (b *Backplane) Publish(ctx context.Context, replica string, payload []byte) error {
	channel := b.channel(replica)
	if len(payload) <= maxInline {
		if err := postgres.Notify(ctx, b.pool, channel, string(inline)+base64.StdEncoding.EncodeToString(payload)); err != nil {
			return fmt.Errorf("backplane: publish to %s: %w", replica, err)
		}
		return nil
	}

	_, err := b.pool.Exec(ctx, `
		WITH message AS (
		    INSERT INTO medusa_ws_messages (payload) VALUES ($2) RETURNING id
		)
		SELECT pg_notify($1, $3 || id::text) FROM message`,
		channel, payload, string(stored),
	)
	if err != nil {
		return fmt.Errorf("backplane: publish to %s: %w", replica, err)
	}
	return nil
}

// Subscribe calls handle with each payload published to replica, one at a
// time, until stop is called. It returns once the database confirmed the
// subscription, which is all ctx bounds, and fails when it has not within
// thirty seconds: a replica that cannot listen is not left serving. After
// that a connection that drops is opened again; what was published
// meanwhile is lost.
//
// While it is subscribed, the replica also deletes the claims and the
// stored messages that ran out, every minute.
func (b *Backplane) Subscribe(ctx context.Context, replica string, handle func(payload []byte)) (stop func(), err error) {
	listening := make(chan struct{})
	heard := sync.OnceFunc(func() { close(listening) })
	opts := []postgres.ListenerOption{postgres.WithOnListening(func(context.Context) { heard() })}
	if b.connect != nil {
		opts = append(opts, postgres.WithListenerConnect(b.connect))
	}
	listener := postgres.NewListener(b.pool, b.logger, opts...)
	listener.Handle(b.channel(replica), func(ctx context.Context, notification string) {
		payload, found, err := b.read(ctx, notification)
		if err != nil {
			if ctx.Err() != nil {
				return // the subscription is stopping
			}
			// At most once: the hub that sent it gives up at its deadline.
			b.logger.WarnContext(ctx, "a message to this replica was dropped", slog.String("backplane", b.name), slog.Any("error", err))
			return
		}
		if found {
			handle(payload)
		}
	})

	// The subscription outlives ctx: stop ends it.
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var work sync.WaitGroup
	work.Go(func() { _ = listener.Start(run) })
	work.Go(func() { b.purgeEvery(run, purgeInterval) })
	stop = sync.OnceFunc(func() {
		cancel()
		work.Wait()
	})

	wait, done := context.WithTimeout(ctx, subscribeTimeout)
	defer done()
	select {
	case <-listening:
		return stop, nil
	case <-wait.Done():
		stop()
		return nil, fmt.Errorf("backplane: subscribe %s: the database did not listen: %w", replica, wait.Err())
	}
}

// read returns the message a notification carries or points to. found is
// false when the row it points to is gone: purged, or read already.
func (b *Backplane) read(ctx context.Context, notification string) (payload []byte, found bool, err error) {
	if notification == "" {
		return nil, false, errors.New("an empty notification")
	}
	switch how, rest := notification[0], notification[1:]; how {
	case inline:
		decoded, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return nil, false, fmt.Errorf("decode the message: %w", err)
		}
		return decoded, true, nil
	case stored:
		id, err := strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("the id of the stored message: %w", err)
		}
		ctx, cancel := context.WithTimeout(ctx, opTimeout)
		defer cancel()
		err = b.pool.QueryRow(ctx, `
			DELETE FROM medusa_ws_messages WHERE id = $1 RETURNING payload`, id).Scan(&payload)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, false, nil
		case err != nil:
			return nil, false, fmt.Errorf("read the stored message %d: %w", id, err)
		}
		return payload, true, nil
	default:
		return nil, false, fmt.Errorf("a notification of a kind this version does not know (%q)", how)
	}
}

// purgeEvery removes what ran out, at each interval, until ctx is done.
func (b *Backplane) purgeEvery(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := b.purge(ctx); err != nil && ctx.Err() == nil {
				b.logger.WarnContext(ctx, "the websocket backplane was not purged", slog.String("backplane", b.name), slog.Any("error", err))
			}
		}
	}
}

// purge deletes the claims that ran out, of every backplane of the
// database, and the stored messages nobody read.
func (b *Backplane) purge(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	if _, err := b.pool.Exec(ctx, `
		DELETE FROM medusa_ws_claims WHERE expires_at <= now()`); err != nil {
		return fmt.Errorf("backplane: purge the claims: %w", err)
	}
	if _, err := b.pool.Exec(ctx, `
		DELETE FROM medusa_ws_messages WHERE created_at < now() - make_interval(secs => $1::double precision)`,
		messageLife.Seconds()); err != nil {
		return fmt.Errorf("backplane: purge the messages: %w", err)
	}
	return nil
}
