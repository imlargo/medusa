package httpclient_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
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

	_ = get(ctx, client)
	_ = get(ctx, client)
	if err := get(ctx, client); !errors.Is(err, httpclient.ErrBreakerOpen) {
		t.Fatalf("the call after two failures = %v, want ErrBreakerOpen", err)
	}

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
