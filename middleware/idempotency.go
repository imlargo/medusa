package middleware

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/apperr"
)

// Errors of the Idempotency middleware. Their codes are part of the contract
// of every API that installs it.
var (
	// ErrIdempotencyKeyInvalid: the header is longer than 255 bytes.
	ErrIdempotencyKeyInvalid = apperr.Invalid("request.idempotency_key_invalid", "the Idempotency-Key header must be at most 255 characters")

	// ErrIdempotencyKeyReused: the key was first sent with another request.
	// A key belongs to one request: a new request needs a new key.
	ErrIdempotencyKeyReused = apperr.FailedPrecondition("request.idempotency_key_reused", "this Idempotency-Key was already used with a different request")

	// ErrIdempotencyInProgress: the first request with this key has not
	// finished. Sending it again later answers with its result.
	ErrIdempotencyInProgress = apperr.Conflict("request.idempotency_in_progress", "a request with this Idempotency-Key is still running")

	// ErrIdempotencyNotReplayable: the first request with this key succeeded,
	// but its response was too large to keep. It is not run again.
	ErrIdempotencyNotReplayable = apperr.Conflict("request.idempotency_not_replayable", "the request with this Idempotency-Key succeeded, but its response was not kept")
)

const (
	// IdempotencyKeyHeader is the request header that carries the key.
	IdempotencyKeyHeader = "Idempotency-Key"

	// IdempotencyReplayedHeader is set to "true" on an answer that was
	// stored by an earlier request and not produced by this one.
	IdempotencyReplayedHeader = "Idempotency-Replayed"

	// DefaultIdempotencyKeep is how long a finished request's answer is kept.
	DefaultIdempotencyKeep = 24 * time.Hour

	// DefaultIdempotencyLock is how long a running request holds its key.
	DefaultIdempotencyLock = 2 * time.Minute

	// DefaultIdempotencyMaxBody is the largest response body kept, 1 MiB.
	DefaultIdempotencyMaxBody = 1 << 20

	maxIdempotencyKeyLength = 255

	// idempotencyStoreTimeout bounds recording the outcome of a request,
	// which happens even when its client is gone.
	idempotencyStoreTimeout = 5 * time.Second
)

// IdempotencyStore keeps the keys and the answers. postgres/idempotency is
// one. Its methods take only standard types, so a store does not import this
// package.
//
// A key lives in a scope and has one of three states: free, claimed by an
// owner until a time, or finished with a response until a time.
type IdempotencyStore interface {
	// Claim takes a free key for owner, for at most lock, and reports
	// claimed. A key whose claim or response has expired is free.
	//
	// When the key is taken it reports the fingerprint it was taken with, and
	// the response when the request that took it has finished: a nil response
	// means it is still running.
	Claim(ctx context.Context, scope, key, owner, fingerprint string, lock time.Duration) (claimed bool, storedFingerprint string, response []byte, err error)

	// Complete stores the response of the key owner claimed, for keep. It
	// does nothing when owner no longer holds the key.
	Complete(ctx context.Context, scope, key, owner string, response []byte, keep time.Duration) error

	// Release frees the key owner claimed. It does nothing when owner no
	// longer holds it.
	Release(ctx context.Context, scope, key, owner string) error
}

type idempotencyConfig struct {
	keep    time.Duration
	lock    time.Duration
	maxBody int
}

// IdempotencyOption configures Idempotency.
type IdempotencyOption func(*idempotencyConfig)

// IdempotencyKeep sets how long an answer is kept, DefaultIdempotencyKeep
// when not set. A key sent again after that runs the request again.
func IdempotencyKeep(d time.Duration) IdempotencyOption {
	return func(c *idempotencyConfig) { c.keep = d }
}

// IdempotencyLock sets how long a running request holds its key,
// DefaultIdempotencyLock when not set. Keep it above the longest a request
// can take: a request still running when its lock ends can be run a second
// time by a retry.
func IdempotencyLock(d time.Duration) IdempotencyOption {
	return func(c *idempotencyConfig) { c.lock = d }
}

// IdempotencyMaxBody sets the largest response body kept,
// DefaultIdempotencyMaxBody when not set.
func IdempotencyMaxBody(bytes int) IdempotencyOption {
	return func(c *idempotencyConfig) { c.maxBody = bytes }
}

// Idempotency makes a request that carries an Idempotency-Key header safe to
// send again: the first one runs, and the next ones with the same key get its
// answer, marked with "Idempotency-Replayed: true", without running. A client
// that timed out can then retry a POST without knowing whether it landed.
//
//   - A request without the header, and a GET, HEAD or OPTIONS, pass through.
//   - Only a success is kept (a status under 400). A request that was refused
//     or failed frees its key, so the same key runs again.
//   - The same key with another method, path, query or body answers 422
//     request.idempotency_key_reused.
//   - A second request while the first is running answers 409
//     request.idempotency_in_progress.
//
// caller names who is asking, usually the authenticated subject, and keys of
// different callers never meet. Install it after the middleware that
// authenticates, so caller can read the result. Every request for which
// caller returns "" shares one scope.
//
// It closes the common gap, not every one. A process that dies after the
// handler committed and before the answer was stored leaves the key claimed
// until its lock ends, and a retry after that runs the handler again. A write
// that must never repeat also puts the key under a unique constraint, in its
// own transaction.
func Idempotency(store IdempotencyStore, caller func(*http.Request) string, opts ...IdempotencyOption) gin.HandlerFunc {
	cfg := idempotencyConfig{keep: DefaultIdempotencyKeep, lock: DefaultIdempotencyLock, maxBody: DefaultIdempotencyMaxBody}
	for _, opt := range opts {
		opt(&cfg)
	}

	return func(c *gin.Context) {
		key := c.GetHeader(IdempotencyKeyHeader)
		if key == "" || isSafeMethod(c.Request.Method) {
			c.Next()
			return
		}
		if len(key) > maxIdempotencyKeyLength {
			medusa.AbortWithError(c, ErrIdempotencyKeyInvalid)
			return
		}

		body, err := readBody(c.Request)
		if err != nil {
			// The handler meets the same error and reports it its own way.
			// A request that cannot be read has no effect to remember.
			c.Next()
			return
		}

		scope := caller(c.Request)
		owner := rand.Text()
		fingerprint := fingerprintOf(c.Request, body)

		claimed, storedFingerprint, stored, err := store.Claim(c.Request.Context(), scope, key, owner, fingerprint, cfg.lock)
		if err != nil {
			// Running without the store would break the promise the header
			// asks for: fail, and let the client retry.
			medusa.AbortWithError(c, fmt.Errorf("idempotency: claim the key: %w", err))
			return
		}
		if !claimed {
			replay(c, fingerprint, storedFingerprint, stored)
			return
		}

		rec := &responseRecorder{ResponseWriter: c.Writer, limit: cfg.maxBody}
		before := c.Writer.Header().Clone()
		c.Writer = rec

		// The outcome is recorded even when the client is gone: that is the
		// request a retry follows.
		finished := false
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), idempotencyStoreTimeout)
			defer cancel()

			if !finished || rec.Status() >= http.StatusBadRequest {
				if err := store.Release(ctx, scope, key, owner); err != nil {
					_ = c.Error(fmt.Errorf("idempotency: release the key: %w", err))
				}
				return
			}

			response, err := json.Marshal(rec.stored(before))
			if err == nil {
				err = store.Complete(ctx, scope, key, owner, response, cfg.keep)
			}
			if err != nil {
				_ = c.Error(fmt.Errorf("idempotency: store the response: %w", err))
			}
		}()

		c.Next()
		finished = true
	}
}

// storedResponse is an answer as the store keeps it.
type storedResponse struct {
	Status int         `json:"status"`
	Header http.Header `json:"header,omitempty"`
	Body   []byte      `json:"body,omitempty"`

	// TooLarge: the body was over the limit and was not kept.
	TooLarge bool `json:"too_large,omitempty"`
}

// replay answers a request whose key was already taken.
func replay(c *gin.Context, fingerprint, storedFingerprint string, stored []byte) {
	if storedFingerprint != fingerprint {
		medusa.AbortWithError(c, ErrIdempotencyKeyReused)
		return
	}
	if stored == nil {
		medusa.AbortWithError(c, ErrIdempotencyInProgress)
		return
	}

	var response storedResponse
	if err := json.Unmarshal(stored, &response); err != nil {
		medusa.AbortWithError(c, fmt.Errorf("idempotency: read the stored response: %w", err))
		return
	}
	if response.TooLarge {
		medusa.AbortWithError(c, ErrIdempotencyNotReplayable)
		return
	}

	header := c.Writer.Header()
	maps.Copy(header, response.Header)
	header.Set(IdempotencyReplayedHeader, "true")
	c.Status(response.Status)
	_, _ = c.Writer.Write(response.Body)
	c.Abort()
}

func isSafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// readBody reads the whole body and puts it back for the handler. On an
// error the handler gets what was read followed by the same error.
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		r.Body = &failedBody{Reader: io.MultiReader(bytes.NewReader(body), failingReader{err}), Closer: r.Body}
		return nil, err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

type failedBody struct {
	io.Reader
	io.Closer
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

// fingerprintOf identifies what a request asks for: the same key with another
// fingerprint is another request.
func fingerprintOf(r *http.Request, body []byte) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s\n%s\n%s\n", r.Method, r.URL.Path, r.URL.RawQuery)
	_, _ = hash.Write(body)
	return hex.EncodeToString(hash.Sum(nil))
}

// responseRecorder keeps a copy of the body a handler writes, up to limit.
type responseRecorder struct {
	gin.ResponseWriter

	body     bytes.Buffer
	limit    int
	tooLarge bool
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	r.keep(p)
	return r.ResponseWriter.Write(p)
}

func (r *responseRecorder) WriteString(s string) (int, error) {
	r.keep([]byte(s))
	return r.ResponseWriter.WriteString(s)
}

func (r *responseRecorder) keep(p []byte) {
	if r.tooLarge {
		return
	}
	if r.body.Len()+len(p) > r.limit {
		r.tooLarge = true
		r.body.Reset()
		return
	}
	r.body.Write(p)
}

// stored is the answer to keep: the status, the body, and the headers the
// handler added to those the earlier middleware had set, which a replay gets
// fresh.
func (r *responseRecorder) stored(before http.Header) storedResponse {
	response := storedResponse{Status: r.Status(), TooLarge: r.tooLarge}
	if r.tooLarge {
		return response
	}

	response.Body = r.body.Bytes()
	response.Header = make(http.Header)
	for name, values := range r.Header() {
		if _, set := before[name]; !set {
			response.Header[name] = values
		}
	}
	return response
}
