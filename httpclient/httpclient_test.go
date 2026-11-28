package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/httpclient"
)

// server answers each request with the next handler, repeating the last one,
// and counts the requests it received.
func server(t *testing.T, handlers ...http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1
		handlers[min(n, len(handlers)-1)](w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func fast(opts ...httpclient.Option) *httpclient.Client {
	return httpclient.New(append([]httpclient.Option{httpclient.WithBackoff(time.Millisecond)}, opts...)...)
}

func TestJSONSendsAndDecodes(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/users" || r.URL.Query().Get("page") != "2" {
			t.Errorf("URL = %s, want /v1/users?page=2", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers = %v", r.Header)
		}
		if string(body) != `{"name":"ada"}` {
			t.Errorf("body = %s", body)
		}
		_, _ = w.Write([]byte(`{"id":7}`))
	})
	client := fast(httpclient.WithBaseURL(srv.URL+"/v1"), httpclient.WithHeader("Authorization", "Bearer key"))

	var out struct{ ID int }
	if err := client.JSON(t.Context(), http.MethodPost, "/users?page=2", map[string]string{"name": "ada"}, &out); err != nil {
		t.Fatalf("JSON() = %v", err)
	}
	if out.ID != 7 {
		t.Errorf("decoded ID = %d, want 7", out.ID)
	}
}

// A request made while serving another carries that request's ID, so one ID
// follows the work across services.
func TestTheRequestIDIsSentAlong(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Request-ID"); got != "req-1" {
			t.Errorf("X-Request-ID = %q, want req-1", got)
		}
	})

	ctx := medusa.WithRequestID(t.Context(), "req-1")
	if err := fast().JSON(ctx, http.MethodGet, srv.URL, nil, nil); err != nil {
		t.Fatalf("JSON() = %v", err)
	}
}

// A rejection is the caller's to interpret, so it is not dressed up as an
// application error: unhandled, it must become a 500, not the dependency's
// status.
func TestARejectionIsAStatusError(t *testing.T) {
	srv, calls := server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"no such customer"}`))
	})

	err := fast().JSON(t.Context(), http.MethodGet, srv.URL, nil, nil)

	statusErr, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || statusErr.Status != http.StatusNotFound || !strings.Contains(string(statusErr.Body), "no such customer") {
		t.Fatalf("err = %v, want a StatusError with the 404 and its body", err)
	}
	if got := apperr.From(err).Kind(); got != apperr.KindInternal {
		t.Errorf("kind = %s, want internal for an unhandled rejection", got)
	}
	if calls.Load() != 1 {
		t.Errorf("requests = %d, want 1: a rejection is not retried", calls.Load())
	}
}

func TestAnOverloadedServiceIsRetriedThenUnavailable(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		srv, calls := server(t, status(http.StatusServiceUnavailable), status(http.StatusBadGateway), status(http.StatusOK))

		if err := fast().JSON(t.Context(), http.MethodGet, srv.URL, nil, nil); err != nil {
			t.Fatalf("JSON() = %v, want the third attempt to succeed", err)
		}
		if calls.Load() != 3 {
			t.Errorf("requests = %d, want 3", calls.Load())
		}
	})

	t.Run("gives up", func(t *testing.T) {
		srv, calls := server(t, status(http.StatusServiceUnavailable))

		err := fast(httpclient.WithRetries(1)).JSON(t.Context(), http.MethodGet, srv.URL, nil, nil)

		if !errors.Is(err, httpclient.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if statusErr, ok := errors.AsType[*httpclient.StatusError](err); !ok || statusErr.Status != http.StatusServiceUnavailable {
			t.Errorf("cause = %v, want the 503", err)
		}
		if calls.Load() != 2 {
			t.Errorf("requests = %d, want 2", calls.Load())
		}
	})
}

// The first attempt of a POST may have been applied, so sending it again can
// charge a card twice. An Idempotency-Key is the server's promise it cannot.
func TestAPostIsRetriedOnlyWithAnIdempotencyKey(t *testing.T) {
	post := func(t *testing.T, key string) int32 {
		srv, calls := server(t, status(http.StatusServiceUnavailable), status(http.StatusOK))

		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(`{"amount":10}`))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := fast().Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return calls.Load()
	}

	if got := post(t, ""); got != 1 {
		t.Errorf("requests without a key = %d, want 1", got)
	}
	if got := post(t, "key-1"); got != 2 {
		t.Errorf("requests with a key = %d, want 2", got)
	}
}

func TestARetrySendsTheBodyAgain(t *testing.T) {
	var bodies []string
	srv, _ := server(t,
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(body))
			w.WriteHeader(http.StatusServiceUnavailable)
		},
		func(_ http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(body))
		},
	)

	if err := fast().JSON(t.Context(), http.MethodPut, srv.URL, map[string]int{"n": 1}, nil); err != nil {
		t.Fatalf("JSON() = %v", err)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] || bodies[1] != `{"n":1}` {
		t.Errorf("bodies = %q, want the same body twice", bodies)
	}
}

func TestRetryAfterIsHonored(t *testing.T) {
	srv, _ := server(t,
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		},
		status(http.StatusOK),
	)

	start := time.Now()
	if err := fast().JSON(t.Context(), http.MethodGet, srv.URL, nil, nil); err != nil {
		t.Fatalf("JSON() = %v", err)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("retried after %s, want the second the server asked for", elapsed)
	}
}

func TestAnUnreachableServiceIsUnavailable(t *testing.T) {
	srv, _ := server(t, status(http.StatusOK))
	url := srv.URL
	srv.Close()

	err := fast(httpclient.WithRetries(0)).JSON(t.Context(), http.MethodGet, url, nil, nil)
	if !errors.Is(err, httpclient.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestASlowServiceIsUnavailableAfterTheTimeout(t *testing.T) {
	srv, _ := server(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})

	err := fast(httpclient.WithTimeout(50*time.Millisecond), httpclient.WithRetries(0)).JSON(t.Context(), http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, httpclient.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

// When the caller's own context ends, the outcome is the caller's (canceled
// or out of time), not a claim that the other service is down.
func TestTheCallersCancellationIsNotBlamedOnTheService(t *testing.T) {
	srv, _ := server(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	err := fast().JSON(ctx, http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, httpclient.ErrUnavailable) {
		t.Errorf("err = %v, want context.Canceled and not ErrUnavailable", err)
	}
}

func TestAResponseOverTheCapFails(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("a", 4096) + `"}`))
	})

	var out map[string]string
	err := fast(httpclient.WithMaxResponseBytes(1024)).JSON(t.Context(), http.MethodGet, srv.URL, nil, &out)

	if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
		t.Errorf("err = %v, want *http.MaxBytesError", err)
	}
}

// A presigned URL's query string is its credential, and errors are logged
// and stored: none of them may carry it, whatever went wrong.
func TestErrorsNeverCarryTheQueryStringOrTheUser(t *testing.T) {
	const secret = "X-Amz-Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"

	assertSafe := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("err = nil, want a failure")
		}
		for _, leaked := range []string{"X-Amz-Signature", "5d672d79", "s3cret", "?"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("err = %q, want no %q in it", err, leaked)
			}
		}
		if statusErr, ok := errors.AsType[*httpclient.StatusError](err); ok && strings.ContainsAny(statusErr.URL, "?@") {
			t.Errorf("StatusError.URL = %q, want the scheme, host and path only", statusErr.URL)
		}
		if !strings.Contains(err.Error(), "/bucket/key.png") {
			t.Errorf("err = %q, want it to still name the path", err)
		}
	}
	withCredentials := func(base string) string {
		return strings.Replace(base, "http://", "http://user:s3cret@", 1) + "/bucket/key.png?" + secret
	}

	t.Run("a rejection", func(t *testing.T) {
		srv, _ := server(t, status(http.StatusForbidden))
		assertSafe(t, fast().JSON(t.Context(), http.MethodGet, withCredentials(srv.URL), nil, nil))
	})

	t.Run("an unavailable service", func(t *testing.T) {
		srv, _ := server(t, status(http.StatusServiceUnavailable))
		assertSafe(t, fast(httpclient.WithRetries(0)).JSON(t.Context(), http.MethodGet, withCredentials(srv.URL), nil, nil))
	})

	t.Run("an unreachable service", func(t *testing.T) {
		srv, _ := server(t, status(http.StatusOK))
		url := withCredentials(srv.URL)
		srv.Close()
		assertSafe(t, fast(httpclient.WithRetries(0)).JSON(t.Context(), http.MethodGet, url, nil, nil))
	})

	t.Run("a timeout", func(t *testing.T) {
		srv, _ := server(t, func(http.ResponseWriter, *http.Request) { time.Sleep(200 * time.Millisecond) })
		client := fast(httpclient.WithRetries(0), httpclient.WithTimeout(20*time.Millisecond))
		assertSafe(t, client.JSON(t.Context(), http.MethodGet, withCredentials(srv.URL), nil, nil))
	})

	t.Run("a canceled call", func(t *testing.T) {
		srv, _ := server(t, func(http.ResponseWriter, *http.Request) { time.Sleep(200 * time.Millisecond) })
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		assertSafe(t, fast().JSON(ctx, http.MethodGet, withCredentials(srv.URL), nil, nil))
	})

	t.Run("a response that is not JSON", func(t *testing.T) {
		srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) })
		var out struct{}
		assertSafe(t, fast().JSON(t.Context(), http.MethodGet, withCredentials(srv.URL), nil, &out))
	})

	t.Run("a refused redirect", func(t *testing.T) {
		srv, _ := server(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) })
		refuse := httpclient.WithCheckRedirect(func(*http.Request, []*http.Request) error { return errors.New("redirects are not allowed") })
		assertSafe(t, fast(refuse, httpclient.WithRetries(0)).JSON(t.Context(), http.MethodGet, withCredentials(srv.URL), nil, nil))
	})
}

// A URL someone else chose must not be able to send the request, and its
// body, somewhere else.
func TestRedirectsAreNotFollowedWhenToldNotTo(t *testing.T) {
	var received atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	defer target.Close()

	srv, calls := server(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/stolen", http.StatusTemporaryRedirect)
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/upload", strings.NewReader("the file"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := fast(httpclient.WithNoRedirects()).Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}

	statusErr, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || statusErr.Status != http.StatusTemporaryRedirect {
		t.Fatalf("err = %v, want a StatusError with the 307", err)
	}
	if got := statusErr.Header.Get("Location"); got != target.URL+"/stolen" {
		t.Errorf("Location = %q, want the redirect's target for the caller to judge", got)
	}
	if errors.Is(err, httpclient.ErrUnavailable) {
		t.Error("a redirect is reported as the service being unavailable")
	}
	if received.Load() != 0 || calls.Load() != 1 {
		t.Errorf("the target received %d requests after %d to the first host, want 0 after 1", received.Load(), calls.Load())
	}
}

func TestRedirectsAreFollowedByDefault(t *testing.T) {
	srv, calls := server(t,
		func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/moved", http.StatusFound) },
		status(http.StatusOK),
	)

	if err := fast().JSON(t.Context(), http.MethodGet, srv.URL, nil, nil); err != nil {
		t.Fatalf("JSON() = %v, want the redirect followed", err)
	}
	if calls.Load() != 2 {
		t.Errorf("requests = %d, want 2", calls.Load())
	}
}

// S3 asks clients to retry its 500. Whether a 500 is worth repeating
// depends on the service, so the set is the caller's to change.
func TestWhichStatusesAreRetriedIsConfigurable(t *testing.T) {
	t.Run("a 500 is retried by default when repeating is safe", func(t *testing.T) {
		srv, calls := server(t, status(http.StatusInternalServerError), status(http.StatusOK))

		if err := fast().JSON(t.Context(), http.MethodGet, srv.URL, nil, nil); err != nil {
			t.Fatalf("JSON() = %v, want the second attempt to succeed", err)
		}
		if calls.Load() != 2 {
			t.Errorf("requests = %d, want 2", calls.Load())
		}
	})

	t.Run("a POST is still sent once", func(t *testing.T) {
		srv, calls := server(t, status(http.StatusInternalServerError))

		err := fast().JSON(t.Context(), http.MethodPost, srv.URL, map[string]int{"amount": 5}, nil)

		if !errors.Is(err, httpclient.ErrUnavailable) || calls.Load() != 1 {
			t.Errorf("err = %v after %d requests, want ErrUnavailable after 1", err, calls.Load())
		}
	})

	t.Run("a set without 500", func(t *testing.T) {
		srv, calls := server(t, status(http.StatusInternalServerError))
		client := fast(httpclient.WithRetryOn(http.StatusServiceUnavailable))

		err := client.JSON(t.Context(), http.MethodGet, srv.URL, nil, nil)

		if errors.Is(err, httpclient.ErrUnavailable) || calls.Load() != 1 {
			t.Errorf("err = %v after %d requests, want the StatusError alone after 1", err, calls.Load())
		}
	})

	t.Run("a status added to the set", func(t *testing.T) {
		srv, calls := server(t, status(http.StatusConflict), status(http.StatusOK))
		client := fast(httpclient.WithRetryOn(append(httpclient.DefaultRetryOn(), http.StatusConflict)...))

		if err := client.JSON(t.Context(), http.MethodPut, srv.URL, nil, nil); err != nil || calls.Load() != 2 {
			t.Errorf("JSON() = %v after %d requests, want success on the second", err, calls.Load())
		}
	})
}
