package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/httpclient"
	"github.com/imlargo/medusa/httpclient/httpclienttest"
)

// billing is a client of a fake billing service, with a breaker.
func billing(service *httpclienttest.Transport, breaker httpclient.Breaker, opts ...httpclient.Option) *httpclient.Client {
	opts = append([]httpclient.Option{
		httpclient.WithBaseURL("https://api.billing.test"),
		httpclient.WithTransport(service),
		httpclient.WithBackoff(time.Millisecond),
		httpclient.WithRetries(0),
		httpclient.WithBreaker(breaker),
	}, opts...)
	return httpclient.New(opts...)
}

func get(ctx context.Context, client *httpclient.Client) error {
	return client.JSON(ctx, http.MethodGet, "/v1/invoices", nil, nil)
}

func TestABreakerStopsCallingAServiceThatIsDown(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices", httpclienttest.Response{Status: http.StatusServiceUnavailable})
	client := billing(service, httpclient.Breaker{Failures: 3, Cooldown: time.Hour})
	ctx := t.Context()

	for call := 1; call <= 3; call++ {
		err := get(ctx, client)
		if !errors.Is(err, httpclient.ErrUnavailable) || errors.Is(err, httpclient.ErrBreakerOpen) {
			t.Fatalf("call %d = %v, want the service's own failure", call, err)
		}
	}

	for call := 4; call <= 6; call++ {
		err := get(ctx, client)
		if !errors.Is(err, httpclient.ErrBreakerOpen) {
			t.Errorf("call %d = %v, want ErrBreakerOpen", call, err)
		}
		// The same 503 for the client as when the service answered it.
		if !errors.Is(err, httpclient.ErrUnavailable) || apperr.From(err).Kind() != apperr.KindUnavailable {
			t.Errorf("call %d = %v, want it to be ErrUnavailable", call, err)
		}
	}
	if sent := len(service.Requests()); sent != 3 {
		t.Errorf("the service received %d requests, want 3: an open breaker sends nothing", sent)
	}
}

func TestABreakerCountsOnlyTheServicesOwnFailures(t *testing.T) {
	t.Parallel()

	tests := map[string]httpclienttest.Response{
		"not found":           {Status: http.StatusNotFound},
		"a validation error":  {Status: http.StatusUnprocessableEntity},
		"a redirect":          {Status: http.StatusFound, Header: http.Header{"Location": {"/elsewhere"}}},
		"a status of its own": {Status: http.StatusNotImplemented},
		"success":             {Status: http.StatusNoContent},
		"too many requests":   {Status: http.StatusTooManyRequests},
	}
	for name, response := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			service := httpclienttest.New(t)
			service.Respond("GET /v1/invoices", response)
			client := billing(service, httpclient.Breaker{Failures: 2, Cooldown: time.Hour}, httpclient.WithNoRedirects())

			for range 6 {
				if err := get(t.Context(), client); errors.Is(err, httpclient.ErrBreakerOpen) {
					t.Fatalf("the breaker opened on %s: %v", name, err)
				}
			}
			if sent := len(service.Requests()); sent != 6 {
				t.Errorf("the service received %d requests, want all 6", sent)
			}
		})
	}

	// What the caller did is not the service's failure either.
	t.Run("the caller gave up", func(t *testing.T) {
		t.Parallel()
		service := httpclienttest.New(t)
		service.Respond("GET /v1/invoices", httpclienttest.Response{Status: http.StatusOK})
		client := billing(service, httpclient.Breaker{Failures: 1, Cooldown: time.Hour})

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		for range 3 {
			if err := get(canceled, client); !errors.Is(err, context.Canceled) {
				t.Fatalf("a canceled call = %v, want context.Canceled", err)
			}
		}
		if err := get(t.Context(), client); err != nil {
			t.Errorf("a call after canceled ones = %v, want the breaker still closed", err)
		}
	})
}

func TestABreakerClosesWhenTheServiceIsBack(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices",
		httpclienttest.Response{Err: errors.New("connection refused")},
		httpclienttest.Response{Status: http.StatusBadGateway},
		httpclienttest.Response{Status: http.StatusOK},
	)

	var (
		mu      sync.Mutex
		changes []string
	)
	client := billing(service, httpclient.Breaker{
		Failures: 2,
		Cooldown: 20 * time.Millisecond,
		OnStateChange: func(from, to httpclient.BreakerState) {
			mu.Lock()
			defer mu.Unlock()
			changes = append(changes, from.String()+" -> "+to.String())
		},
	})
	ctx := t.Context()

	// Two failures open it. What an open breaker answers is another test's,
	// with a cooldown no slow machine reaches.
	_ = get(ctx, client)
	_ = get(ctx, client)

	time.Sleep(60 * time.Millisecond)
	for call := 1; call <= 3; call++ {
		if err := get(ctx, client); err != nil {
			t.Fatalf("call %d after the cooldown = %v, want the service's answer", call, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"closed -> open", "open -> half_open", "half_open -> closed"}
	if len(changes) != len(want) {
		t.Fatalf("state changes = %v, want %v", changes, want)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Errorf("state changes = %v, want %v", changes, want)
			break
		}
	}
}

// Each attempt is a request to the service, so a call that retries can open
// the breaker by itself, and stops retrying when it does.
func TestABreakerCountsEveryAttemptOfARetriedCall(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices", httpclienttest.Response{Status: http.StatusServiceUnavailable})
	client := billing(service, httpclient.Breaker{Failures: 2, Cooldown: time.Hour}, httpclient.WithRetries(5))

	err := get(t.Context(), client)
	statusErr, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || statusErr.Status != http.StatusServiceUnavailable || errors.Is(err, httpclient.ErrBreakerOpen) {
		t.Errorf("the call = %v, want the 503 its own attempt got", err)
	}
	if sent := len(service.Requests()); sent != 2 {
		t.Errorf("the service received %d requests, want 2: the breaker opened and the retries stopped", sent)
	}

	if err := get(t.Context(), client); !errors.Is(err, httpclient.ErrBreakerOpen) {
		t.Errorf("the next call = %v, want ErrBreakerOpen", err)
	}
}

func TestWithBreakerRefusesNegativeSettings(t *testing.T) {
	t.Parallel()

	tests := map[string]httpclient.Breaker{
		"negative failures": {Failures: -1},
		"negative cooldown": {Cooldown: -time.Second},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if recover() == nil {
					t.Error("it did not panic")
				}
			}()
			httpclient.WithBreaker(cfg)
		})
	}
}

// hanging is a service that accepts the request and never answers.
type hanging struct{ requests atomic.Int64 }

func (h *hanging) RoundTrip(req *http.Request) (*http.Response, error) {
	h.requests.Add(1)
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// The case a breaker is for: the service hangs, and each caller waits until
// its own time is up. It does not matter whose clock ends the wait.
func TestABreakerOpensOnAServiceThatDoesNotAnswerInTime(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		clientTimeout time.Duration
		callTimeout   time.Duration
		want          error
	}{
		"the client's timeout":     {20 * time.Millisecond, time.Minute, httpclient.ErrUnavailable},
		"the deadline of the call": {time.Minute, 20 * time.Millisecond, context.DeadlineExceeded},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			service := &hanging{}
			client := httpclient.New(
				httpclient.WithBaseURL("https://api.billing.test"),
				httpclient.WithTransport(service),
				httpclient.WithTimeout(tt.clientTimeout),
				httpclient.WithRetries(0),
				httpclient.WithBreaker(httpclient.Breaker{Failures: 2, Cooldown: time.Hour}),
			)
			call := func() error {
				ctx, cancel := context.WithTimeout(t.Context(), tt.callTimeout)
				defer cancel()
				return get(ctx, client)
			}

			for n := 1; n <= 2; n++ {
				if err := call(); !errors.Is(err, tt.want) || errors.Is(err, httpclient.ErrBreakerOpen) {
					t.Fatalf("call %d = %v, want %v", n, err, tt.want)
				}
			}
			if err := call(); !errors.Is(err, httpclient.ErrBreakerOpen) {
				t.Errorf("the call after two that timed out = %v, want ErrBreakerOpen", err)
			}
			if sent := service.requests.Load(); sent != 2 {
				t.Errorf("the service received %d requests, want 2", sent)
			}
		})
	}
}

// impatient is a caller that gives up once its request is on its way.
type impatient struct {
	service http.RoundTripper
	giveUp  atomic.Pointer[context.CancelFunc]
}

func (i *impatient) RoundTrip(req *http.Request) (*http.Response, error) {
	if cancel := i.giveUp.Swap(nil); cancel != nil {
		(*cancel)()
		return nil, req.Context().Err()
	}
	return i.service.RoundTrip(req)
}

// A probe whose caller gave up says nothing about the service: the next
// call is the probe.
func TestABreakerProbesAgainAfterAProbeItsCallerCanceled(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices",
		httpclienttest.Response{Status: http.StatusServiceUnavailable},
		httpclienttest.Response{Status: http.StatusOK},
	)
	caller := &impatient{service: service}
	client := httpclient.New(
		httpclient.WithBaseURL("https://api.billing.test"),
		httpclient.WithTransport(caller),
		httpclient.WithRetries(0),
		httpclient.WithBreaker(httpclient.Breaker{Failures: 1, Cooldown: 20 * time.Millisecond}),
	)

	_ = get(t.Context(), client)
	time.Sleep(60 * time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	caller.giveUp.Store(&cancel)
	if err := get(ctx, client); !errors.Is(err, context.Canceled) {
		t.Fatalf("the canceled probe = %v, want context.Canceled", err)
	}
	for call := 1; call <= 2; call++ {
		if err := get(t.Context(), client); err != nil {
			t.Fatalf("call %d after the canceled probe = %v, want the service's answer", call, err)
		}
	}
}

// A handler that spent its whole deadline before calling has not asked the
// service anything.
func TestACallThatWasAlreadyOverDoesNotCountAgainstTheService(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("POST /v1/invoices", httpclienttest.Response{Status: http.StatusOK})
	client := billing(service, httpclient.Breaker{Failures: 1, Cooldown: time.Hour})

	late, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for range 3 {
		body := &closeRecorder{Reader: strings.NewReader(`{"amount":100}`)}
		req, err := http.NewRequestWithContext(late, http.MethodPost, "/v1/invoices", body)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a call past its deadline = %v, want context.DeadlineExceeded", err)
		}
		if !body.closed.Load() {
			t.Error("the body of a call that was never sent was left open")
		}
	}
	if sent := len(service.Requests()); sent != 0 {
		t.Errorf("the service received %d requests, want none", sent)
	}

	if err := client.JSON(t.Context(), http.MethodPost, "/v1/invoices", nil, nil); err != nil {
		t.Errorf("a call after those = %v, want the breaker still closed", err)
	}
}

// The attempt that opens the breaker is the call's last: waiting to retry
// would hold the caller for a request that will not be sent.
func TestACallDoesNotWaitToRetryOnceTheBreakerIsOpen(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices", httpclienttest.Response{
		Status: http.StatusServiceUnavailable,
		Header: http.Header{"Retry-After": {"5"}},
	})
	client := billing(service, httpclient.Breaker{Failures: 1, Cooldown: time.Hour}, httpclient.WithRetries(3))

	start := time.Now()
	err := get(t.Context(), client)
	if _, ok := errors.AsType[*httpclient.StatusError](err); !ok {
		t.Errorf("the call = %v, want the 503 it got", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the call took %s: it waited for a retry the breaker would refuse", took)
	}
	if sent := len(service.Requests()); sent != 1 {
		t.Errorf("the service received %d requests, want 1", sent)
	}
}

// closeRecorder is a request body that says whether it was closed.
type closeRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeRecorder) Close() error {
	c.closed.Store(true)
	return nil
}

// http.Client closes the body of every request it is given. A call the
// breaker refuses never reaches it, and a body left open is a pipe writer
// blocked forever or a file descriptor leaked.
func TestARefusedCallClosesTheRequestBody(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices", httpclienttest.Response{Status: http.StatusServiceUnavailable})
	client := billing(service, httpclient.Breaker{Failures: 1, Cooldown: time.Hour})
	_ = get(t.Context(), client)

	body := &closeRecorder{Reader: strings.NewReader(`{"amount":100}`)}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/invoices", body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, httpclient.ErrBreakerOpen) {
		t.Fatalf("Do() = %v, want ErrBreakerOpen", err)
	}
	if !body.closed.Load() {
		t.Error("the body of the refused request was left open")
	}
}

// panicking is a transport with a bug.
type panicking struct{ service http.RoundTripper }

func (p panicking) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("X-Panic") != "" {
		panic("a bug in the transport")
	}
	return p.service.RoundTrip(req)
}

// The process survives a panic (the recover middleware, the job runner),
// so the breaker has to as well: the probe that never came back must not
// be waited for.
func TestABreakerSurvivesAProbeThatPanicked(t *testing.T) {
	t.Parallel()
	service := httpclienttest.New(t)
	service.Respond("GET /v1/invoices",
		httpclienttest.Response{Status: http.StatusServiceUnavailable},
		httpclienttest.Response{Status: http.StatusOK},
	)
	client := httpclient.New(
		httpclient.WithBaseURL("https://api.billing.test"),
		httpclient.WithTransport(panicking{service: service}),
		httpclient.WithRetries(0),
		httpclient.WithBreaker(httpclient.Breaker{Failures: 1, Cooldown: 20 * time.Millisecond}),
	)

	_ = get(t.Context(), client)
	time.Sleep(60 * time.Millisecond)

	func() {
		defer func() { _ = recover() }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/invoices", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Panic", "1")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		t.Error("the transport did not panic")
	}()

	if err := get(t.Context(), client); err != nil {
		t.Errorf("the call after the probe that panicked = %v, want it sent as the next probe", err)
	}
}
