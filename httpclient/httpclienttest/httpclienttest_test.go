package httpclienttest_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/httpclient"
	"github.com/imlargo/medusa/httpclient/httpclienttest"
)

type customer struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

func newClient(transport *httpclienttest.Transport, opts ...httpclient.Option) *httpclient.Client {
	opts = append([]httpclient.Option{
		httpclient.WithBaseURL("https://api.billing.test"),
		httpclient.WithTransport(transport),
		httpclient.WithBackoff(time.Millisecond),
	}, opts...)
	return httpclient.New(opts...)
}

func TestTransportAnswersByMethodAndPathAndKeepsTheRequests(t *testing.T) {
	t.Parallel()
	billing := httpclienttest.New(t)
	billing.Respond("GET /v1/customers/{id}", httpclienttest.JSON(http.StatusOK, customer{ID: "cus_7", Name: "Ada"}))
	billing.Respond("POST /v1/customers", httpclienttest.JSON(http.StatusCreated, customer{ID: "cus_8"}))
	client := newClient(billing, httpclient.WithHeader("Authorization", "Bearer key"))
	ctx := t.Context()

	var found customer
	if err := client.JSON(ctx, http.MethodGet, "/v1/customers/cus_7?expand=cards", nil, &found); err != nil {
		t.Fatalf("GET = %v", err)
	}
	if found != (customer{ID: "cus_7", Name: "Ada"}) {
		t.Errorf("GET decoded %+v, want the customer the test set", found)
	}

	var created customer
	if err := client.JSON(ctx, http.MethodPost, "/v1/customers", customer{Name: "Grace"}, &created); err != nil {
		t.Fatalf("POST = %v", err)
	}
	if created.ID != "cus_8" {
		t.Errorf("POST decoded %+v, want cus_8", created)
	}

	requests := billing.Requests()
	if len(requests) != 2 {
		t.Fatalf("Requests() has %d requests, want 2", len(requests))
	}
	get, post := requests[0], requests[1]
	if get.Method != http.MethodGet || get.URL.Host != "api.billing.test" || get.URL.Path != "/v1/customers/cus_7" || get.URL.Query().Get("expand") != "cards" {
		t.Errorf("the first request is %s %s, want the GET as it was sent", get.Method, get.URL)
	}
	if get.Header.Get("Authorization") != "Bearer key" {
		t.Errorf("the request's headers are %v, want the client's Authorization", get.Header)
	}
	if post.Method != http.MethodPost || string(post.Body) != `{"id":"","name":"Grace"}` {
		t.Errorf("the second request is %s with body %s, want the POST and its JSON", post.Method, post.Body)
	}
}

// Responses are given in order, so a test can put a service down and bring
// it back: what a retry, a breaker or a fallback has to handle.
func TestTransportAnswersInOrderAndRepeatsTheLastResponse(t *testing.T) {
	t.Parallel()
	billing := httpclienttest.New(t)
	billing.Respond("GET /v1/customers/cus_7",
		httpclienttest.Response{Err: errors.New("connection refused")},
		httpclienttest.Response{Status: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"0"}}, Body: "down for maintenance"},
		httpclienttest.JSON(http.StatusOK, customer{ID: "cus_7"}),
	)
	ctx := t.Context()

	// Without retries each call sees one response.
	once := newClient(billing, httpclient.WithRetries(0))
	err := once.JSON(ctx, http.MethodGet, "/v1/customers/cus_7", nil, nil)
	if !errors.Is(err, httpclient.ErrUnavailable) {
		t.Errorf("the first call = %v, want ErrUnavailable for a service that cannot be reached", err)
	}
	err = once.JSON(ctx, http.MethodGet, "/v1/customers/cus_7", nil, nil)
	statusErr, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok || statusErr.Status != http.StatusServiceUnavailable || !strings.Contains(string(statusErr.Body), "maintenance") {
		t.Errorf("the second call = %v, want the 503 with its body", err)
	}
	for call := 3; call <= 4; call++ {
		if err := once.JSON(ctx, http.MethodGet, "/v1/customers/cus_7", nil, nil); err != nil {
			t.Errorf("call %d = %v, want the last response, which repeats", call, err)
		}
	}

	// Set again, the responses start over: a client that retries gets
	// through all three in one call.
	billing.Respond("GET /v1/customers/cus_7",
		httpclienttest.Response{Err: errors.New("connection refused")},
		httpclienttest.Response{Status: http.StatusServiceUnavailable},
		httpclienttest.JSON(http.StatusOK, customer{ID: "cus_7"}),
	)
	before := len(billing.Requests())
	if err := newClient(billing, httpclient.WithRetries(2)).JSON(ctx, http.MethodGet, "/v1/customers/cus_7", nil, nil); err != nil {
		t.Errorf("a call with two retries = %v, want it to reach the third response", err)
	}
	if sent := len(billing.Requests()) - before; sent != 3 {
		t.Errorf("the retrying call sent %d requests, want 3", sent)
	}
}

func TestTransportTellsServicesApartByHost(t *testing.T) {
	t.Parallel()
	services := httpclienttest.New(t)
	services.Respond("GET api.billing.test/v1/status", httpclienttest.Response{Body: "billing"})
	services.Respond("GET api.mail.test/v1/status", httpclienttest.Response{Body: "mail"})

	for _, host := range []string{"api.billing.test", "api.mail.test"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/v1/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Any http.Client: the transport is a plain http.RoundTripper.
		resp, err := (&http.Client{Transport: services}).Do(req)
		if err != nil {
			t.Fatalf("GET %s = %v", host, err)
		}
		body := make([]byte, 16)
		n, _ := resp.Body.Read(body)
		_ = resp.Body.Close()
		if got := string(body[:n]); resp.StatusCode != http.StatusOK || !strings.HasPrefix(host, "api."+got) {
			t.Errorf("GET %s = %d %q, want 200 and that service's answer", host, resp.StatusCode, got)
		}
	}
}

// A callback or a webhook URL often has no path at all. It is sent as "/".
func TestTransportMatchesAURLWithoutAPath(t *testing.T) {
	t.Parallel()
	hooks := httpclienttest.New(t)
	hooks.Respond("POST /", httpclienttest.Response{Status: http.StatusAccepted})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://hooks.example.test", strings.NewReader(`{"event":"paid"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpclient.New(httpclient.WithTransport(hooks)).Do(req)
	if err != nil {
		t.Fatalf("Do() = %v", err)
	}
	_ = resp.Body.Close()

	requests := hooks.Requests()
	if resp.StatusCode != http.StatusAccepted || len(requests) != 1 || string(requests[0].Body) != `{"event":"paid"}` {
		t.Errorf("the answer is %d and the requests %+v, want 202 and the one POST with its body", resp.StatusCode, requests)
	}
}

// recorder stands for the test the transport would fail.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

// A call the test did not expect is a finding. Answering it 404 would let
// it pass as a provider's "not found".
func TestTransportFailsTheTestOnARequestNothingWasSetFor(t *testing.T) {
	t.Parallel()
	failed := &recorder{TB: t}
	billing := httpclienttest.New(failed)
	billing.Respond("GET /v1/customers/cus_7", httpclienttest.JSON(http.StatusOK, customer{ID: "cus_7"}))
	client := newClient(billing, httpclient.WithRetries(0))

	for _, call := range []struct{ method, path string }{
		{http.MethodGet, "/v1/customers/cus_8"},
		{http.MethodDelete, "/v1/customers/cus_7"},
	} {
		if err := client.JSON(t.Context(), call.method, call.path, nil, nil); err == nil {
			t.Errorf("%s %s = nil, want an error", call.method, call.path)
		}
	}

	if len(failed.errors) != 2 || !strings.Contains(failed.errors[0], "GET /v1/customers/cus_8") || !strings.Contains(failed.errors[1], "DELETE /v1/customers/cus_7") {
		t.Errorf("the test was failed with %q, want one failure naming each request", failed.errors)
	}
	if got := len(billing.Requests()); got != 2 {
		t.Errorf("Requests() has %d requests, want the 2 unexpected ones too", got)
	}
}
