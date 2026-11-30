package middleware_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa/middleware"
)

// memoryStore is an IdempotencyStore in a map, with the contract of the
// interface and a clock the test moves.
type memoryStore struct {
	mu      sync.Mutex
	now     time.Time
	entries map[string]*memoryEntry
	err     error
}

type memoryEntry struct {
	owner       string
	fingerprint string
	response    []byte
	until       time.Time
}

func newMemoryStore() *memoryStore {
	return &memoryStore{now: time.Unix(1_700_000_000, 0), entries: map[string]*memoryEntry{}}
}

func (s *memoryStore) Claim(_ context.Context, scope, key, owner, fingerprint string, lock time.Duration) (bool, string, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, "", nil, s.err
	}

	id := scope + "\x00" + key
	if entry, taken := s.entries[id]; taken && s.now.Before(entry.until) {
		return false, entry.fingerprint, entry.response, nil
	}
	s.entries[id] = &memoryEntry{owner: owner, fingerprint: fingerprint, until: s.now.Add(lock)}
	return true, "", nil, nil
}

func (s *memoryStore) Complete(_ context.Context, scope, key, owner string, response []byte, keep time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.entries[scope+"\x00"+key]; ok && entry.owner == owner && entry.response == nil {
		entry.response = response
		entry.until = s.now.Add(keep)
	}
	return nil
}

func (s *memoryStore) Release(_ context.Context, scope, key, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.entries[scope+"\x00"+key]; ok && entry.owner == owner && entry.response == nil {
		delete(s.entries, scope+"\x00"+key)
	}
	return nil
}

func (s *memoryStore) advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(d)
}

// callerHeader names the caller in these tests.
const callerHeader = "X-Caller"

func idempotentRouter(store middleware.IdempotencyStore, handler gin.HandlerFunc, opts ...middleware.IdempotencyOption) *gin.Engine {
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Header("X-Request-ID", c.GetHeader("X-Request-ID")) })
	router.Use(middleware.Idempotency(store, func(r *http.Request) string { return r.Header.Get(callerHeader) }, opts...))
	router.Any("/orders", handler)
	router.Any("/refunds", handler)
	return router
}

type request struct {
	method, path, body, key, caller, requestID string
}

func (r request) send(router http.Handler) *httptest.ResponseRecorder {
	if r.method == "" {
		r.method = http.MethodPost
	}
	if r.path == "" {
		r.path = "/orders"
	}
	req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
	if r.key != "" {
		req.Header.Set(middleware.IdempotencyKeyHeader, r.key)
	}
	req.Header.Set(callerHeader, r.caller)
	req.Header.Set("X-Request-ID", r.requestID)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// counting answers 201 with the number of times it ran, and a Location.
func counting(runs *atomic.Int32) gin.HandlerFunc {
	return func(c *gin.Context) {
		n := runs.Add(1)
		c.Header("Location", "/orders/1")
		c.JSON(http.StatusCreated, gin.H{"run": n})
	}
}

func TestIdempotencyReplaysTheFirstAnswer(t *testing.T) {
	var runs atomic.Int32
	router := idempotentRouter(newMemoryStore(), counting(&runs))

	first := request{body: `{"sku":"a"}`, key: "k1", requestID: "req-1"}.send(router)
	second := request{body: `{"sku":"a"}`, key: "k1", requestID: "req-2"}.send(router)

	if runs.Load() != 1 {
		t.Fatalf("the handler ran %d times, want 1", runs.Load())
	}
	if first.Code != http.StatusCreated || first.Header().Get(middleware.IdempotencyReplayedHeader) != "" {
		t.Errorf("first = %d, replayed %q; want 201 and not replayed", first.Code, first.Header().Get(middleware.IdempotencyReplayedHeader))
	}
	if second.Code != http.StatusCreated || second.Body.String() != first.Body.String() {
		t.Errorf("second = %d %s, want the first answer: 201 %s", second.Code, second.Body, first.Body)
	}
	if second.Header().Get(middleware.IdempotencyReplayedHeader) != "true" {
		t.Error("the second answer is not marked as replayed")
	}
	if got := second.Header().Get("Location"); got != "/orders/1" {
		t.Errorf("Location on the replay = %q, want the handler's header", got)
	}
	if got := second.Header().Get("Content-Type"); got != first.Header().Get("Content-Type") {
		t.Errorf("Content-Type on the replay = %q, want %q", got, first.Header().Get("Content-Type"))
	}
	// A header set before the middleware belongs to each request.
	if got := second.Header().Get("X-Request-ID"); got != "req-2" {
		t.Errorf("X-Request-ID on the replay = %q, want this request's", got)
	}
}

func TestIdempotencyPassesThroughWhatItDoesNotCover(t *testing.T) {
	tests := []struct {
		name string
		req  request
	}{
		{"no key", request{body: `{}`}},
		{"a GET with a key", request{method: http.MethodGet, key: "k1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runs atomic.Int32
			router := idempotentRouter(newMemoryStore(), counting(&runs))

			tt.req.send(router)
			second := tt.req.send(router)

			if runs.Load() != 2 {
				t.Errorf("the handler ran %d times, want 2", runs.Load())
			}
			if second.Header().Get(middleware.IdempotencyReplayedHeader) != "" {
				t.Error("the second answer is marked as replayed")
			}
		})
	}
}

func TestIdempotencyRefusesAKeyUsedForAnotherRequest(t *testing.T) {
	first := request{body: `{"sku":"a"}`, key: "k1"}

	tests := []struct {
		name string
		req  request
	}{
		{"another body", request{body: `{"sku":"b"}`, key: "k1"}},
		{"another path", request{path: "/refunds", body: `{"sku":"a"}`, key: "k1"}},
		{"another query", request{path: "/orders?dry_run=1", body: `{"sku":"a"}`, key: "k1"}},
		{"another method", request{method: http.MethodPatch, body: `{"sku":"a"}`, key: "k1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runs atomic.Int32
			router := idempotentRouter(newMemoryStore(), counting(&runs))

			first.send(router)
			rec := tt.req.send(router)

			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), middleware.ErrIdempotencyKeyReused.Code()) {
				t.Errorf("answer = %d %s, want 422 %s", rec.Code, rec.Body, middleware.ErrIdempotencyKeyReused.Code())
			}
			if runs.Load() != 1 {
				t.Errorf("the handler ran %d times, want 1", runs.Load())
			}
		})
	}
}

func TestIdempotencyKeepsCallersApart(t *testing.T) {
	var runs atomic.Int32
	router := idempotentRouter(newMemoryStore(), counting(&runs))

	request{body: `{}`, key: "k1", caller: "ada"}.send(router)
	other := request{body: `{}`, key: "k1", caller: "grace"}.send(router)

	if runs.Load() != 2 {
		t.Errorf("the handler ran %d times, want once per caller", runs.Load())
	}
	if other.Header().Get(middleware.IdempotencyReplayedHeader) != "" {
		t.Error("a caller got the answer stored for another")
	}
}

func TestIdempotencyAnswersConflictWhileTheFirstRuns(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	router := idempotentRouter(newMemoryStore(), func(c *gin.Context) {
		close(started)
		<-finish
		c.Status(http.StatusNoContent)
	})

	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- request{body: `{}`, key: "k1"}.send(router) }()
	<-started

	during := request{body: `{}`, key: "k1"}.send(router)
	if during.Code != http.StatusConflict || !strings.Contains(during.Body.String(), middleware.ErrIdempotencyInProgress.Code()) {
		t.Errorf("during the first = %d %s, want 409 %s", during.Code, during.Body, middleware.ErrIdempotencyInProgress.Code())
	}

	close(finish)
	if first := <-done; first.Code != http.StatusNoContent {
		t.Fatalf("first = %d, want 204", first.Code)
	}

	after := request{body: `{}`, key: "k1"}.send(router)
	if after.Code != http.StatusNoContent || after.Header().Get(middleware.IdempotencyReplayedHeader) != "true" {
		t.Errorf("after the first = %d, replayed %q; want the stored 204", after.Code, after.Header().Get(middleware.IdempotencyReplayedHeader))
	}
}

func TestIdempotencyFreesTheKeyOfARequestWithNoEffect(t *testing.T) {
	tests := []struct {
		name    string
		handler func(run int32, c *gin.Context)
	}{
		{"refused", func(run int32, c *gin.Context) {
			if run == 1 {
				c.JSON(http.StatusUnprocessableEntity, gin.H{"code": "order.out_of_stock"})
				return
			}
			c.Status(http.StatusCreated)
		}},
		{"failed", func(run int32, c *gin.Context) {
			if run == 1 {
				c.Status(http.StatusInternalServerError)
				return
			}
			c.Status(http.StatusCreated)
		}},
		{"panicked", func(run int32, c *gin.Context) {
			if run == 1 {
				panic("boom")
			}
			c.Status(http.StatusCreated)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runs atomic.Int32
			router := gin.New()
			router.Use(middleware.Recover(slog.New(slog.DiscardHandler)))
			router.Use(middleware.Idempotency(newMemoryStore(), func(*http.Request) string { return "" }))
			router.POST("/orders", func(c *gin.Context) { tt.handler(runs.Add(1), c) })

			if first := (request{body: `{}`, key: "k1"}).send(router); first.Code < http.StatusBadRequest {
				t.Fatalf("first = %d, want an error", first.Code)
			}
			second := request{body: `{}`, key: "k1"}.send(router)

			if second.Code != http.StatusCreated || runs.Load() != 2 {
				t.Errorf("second = %d after %d runs, want the handler to run again and answer 201", second.Code, runs.Load())
			}
		})
	}
}

func TestIdempotencyForgetsAfterKeep(t *testing.T) {
	var runs atomic.Int32
	store := newMemoryStore()
	router := idempotentRouter(store, counting(&runs), middleware.IdempotencyKeep(time.Hour))

	request{body: `{}`, key: "k1"}.send(router)
	store.advance(59 * time.Minute)
	request{body: `{}`, key: "k1"}.send(router)
	if runs.Load() != 1 {
		t.Fatalf("the handler ran %d times inside the hour, want 1", runs.Load())
	}

	store.advance(2 * time.Minute)
	request{body: `{}`, key: "k1"}.send(router)
	if runs.Load() != 2 {
		t.Errorf("the handler ran %d times after the hour, want 2", runs.Load())
	}
}

func TestIdempotencyDoesNotRepeatAResponseTooLargeToKeep(t *testing.T) {
	var runs atomic.Int32
	router := idempotentRouter(newMemoryStore(), func(c *gin.Context) {
		runs.Add(1)
		c.String(http.StatusOK, strings.Repeat("x", 64))
	}, middleware.IdempotencyMaxBody(16))

	if first := (request{body: `{}`, key: "k1"}).send(router); first.Code != http.StatusOK || first.Body.Len() != 64 {
		t.Fatalf("first = %d with %d bytes, want the whole answer", first.Code, first.Body.Len())
	}
	second := request{body: `{}`, key: "k1"}.send(router)

	if runs.Load() != 1 {
		t.Errorf("the handler ran %d times, want 1", runs.Load())
	}
	if second.Code != http.StatusConflict || !strings.Contains(second.Body.String(), middleware.ErrIdempotencyNotReplayable.Code()) {
		t.Errorf("second = %d %s, want 409 %s", second.Code, second.Body, middleware.ErrIdempotencyNotReplayable.Code())
	}
}

func TestIdempotencyRefusesWhatItCannotProtect(t *testing.T) {
	t.Run("a key that is too long", func(t *testing.T) {
		var runs atomic.Int32
		router := idempotentRouter(newMemoryStore(), counting(&runs))

		rec := request{body: `{}`, key: strings.Repeat("k", 256)}.send(router)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), middleware.ErrIdempotencyKeyInvalid.Code()) {
			t.Errorf("answer = %d %s, want 400 %s", rec.Code, rec.Body, middleware.ErrIdempotencyKeyInvalid.Code())
		}
		if runs.Load() != 0 {
			t.Error("the handler ran")
		}
	})

	t.Run("a store that is down", func(t *testing.T) {
		var runs atomic.Int32
		store := newMemoryStore()
		store.err = errors.New("connection refused")
		router := idempotentRouter(store, counting(&runs))

		rec := request{body: `{}`, key: "k1"}.send(router)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("answer = %d, want 500", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "connection refused") {
			t.Errorf("the answer quotes the store's error: %s", rec.Body)
		}
		if runs.Load() != 0 {
			t.Error("the handler ran without the store")
		}
	})
}

func TestIdempotencyGivesTheHandlerTheBody(t *testing.T) {
	var got string
	router := idempotentRouter(newMemoryStore(), func(c *gin.Context) {
		raw, _ := c.GetRawData()
		got = string(raw)
		c.Status(http.StatusNoContent)
	})

	request{body: `{"sku":"a"}`, key: "k1"}.send(router)
	if got != `{"sku":"a"}` {
		t.Errorf("the handler read %q, want the request body", got)
	}
}

func TestIdempotencyLeavesAnUnreadableBodyToTheHandler(t *testing.T) {
	var readErr error
	router := gin.New()
	router.Use(middleware.BodyLimit(8))
	router.Use(middleware.Idempotency(newMemoryStore(), func(*http.Request) string { return "" }))
	router.POST("/orders", func(c *gin.Context) {
		_, readErr = c.GetRawData()
		c.Status(http.StatusRequestEntityTooLarge)
	})

	request{body: strings.Repeat("x", 64), key: "k1"}.send(router)

	var tooLarge *http.MaxBytesError
	if !errors.As(readErr, &tooLarge) {
		t.Errorf("the handler's read = %v, want the body limit's error", readErr)
	}
}
