// Package httpclienttest stands in for the services a test's code calls: an
// http.RoundTripper that answers each request with what the test set for its
// method and path, and keeps the requests it got. Nothing listens on a port.
//
//	stripe := httpclienttest.New(t)
//	stripe.Respond("GET /v1/customers/cus_7", httpclienttest.JSON(http.StatusOK, Customer{ID: "cus_7"}))
//	// Down once, then fine: what a retry meets.
//	stripe.Respond("PUT /v1/customers/cus_7",
//	    httpclienttest.Response{Status: http.StatusServiceUnavailable},
//	    httpclienttest.JSON(http.StatusOK, Customer{ID: "cus_7"}),
//	)
//
//	client := httpclient.New(
//	    httpclient.WithBaseURL("https://api.stripe.test"),
//	    httpclient.WithTransport(stripe),
//	)
//	// ...run the code under test with client...
//
//	for _, req := range stripe.Requests() {
//	    // what was sent: req.Method, req.URL, req.Header, req.Body
//	}
//
// It is an http.RoundTripper like any other, so it also serves an
// *http.Client that is not Medusa's.
//
// A request nothing was set for fails the test through its testing.TB, so
// the code under test must have stopped calling by the time the test ends,
// as with any use of a test's t from another goroutine.
package httpclienttest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Response is one answer to a request.
type Response struct {
	// Status is the HTTP status, 200 when zero.
	Status int

	// Header holds the response's headers, such as Retry-After.
	Header http.Header

	Body string

	// Err makes the request fail before any response, as a service that
	// cannot be reached does. The other fields are then ignored.
	Err error
}

// JSON is a response with body encoded as JSON. It panics on a body that
// does not encode, a mistake in the test.
func JSON(status int, body any) Response {
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(fmt.Sprintf("httpclienttest: encode the body of a response: %v", err))
	}
	return Response{
		Status: status,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   string(encoded),
	}
}

// Request is a request the transport received.
type Request struct {
	Method string
	URL    *url.URL
	Header http.Header
	Body   []byte
}

// Transport answers requests with the responses set by Respond. It is safe
// for concurrent use.
type Transport struct {
	t testing.TB

	mu       sync.Mutex
	mux      *http.ServeMux
	routes   map[string]*route
	requests []Request
}

var _ http.RoundTripper = (*Transport)(nil)

// route is what one pattern answers with. It is an http.Handler only so the
// ServeMux can find it: it is never served.
type route struct {
	responses []Response
	next      int
}

func (*route) ServeHTTP(http.ResponseWriter, *http.Request) {}

// New returns a transport with no responses set: every request fails, and
// fails the test, until Respond says how to answer it.
func New(t testing.TB) *Transport {
	return &Transport{t: t, mux: http.NewServeMux(), routes: map[string]*route{}}
}

// Respond sets how requests that match pattern are answered. The pattern is
// one of http.ServeMux: a method and a path, "GET /v1/users/7", with
// wildcards, "GET /v1/users/{id}", and a host only when the test tells two
// services apart, "POST api.example.test/v1/charges". The host is written
// without a port, which the match ignores, and the path as the request
// sends it: one the mux would redirect ("/v1//users", or "/v1/users" for
// the pattern "/v1/users/") matches nothing.
//
// The first matching request gets the first response, the next the second,
// and so on; the last one answers every request after it. Calling Respond
// again for the same pattern replaces its responses and starts over.
//
// It panics without a response, or on a pattern that http.ServeMux refuses:
// mistakes in the test.
func (tr *Transport) Respond(pattern string, responses ...Response) {
	if len(responses) == 0 {
		panic("httpclienttest: Respond needs at least one response for " + pattern)
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()

	matched, exists := tr.routes[pattern]
	if !exists {
		matched = &route{}
		tr.routes[pattern] = matched
		tr.mux.Handle(pattern, matched)
	}
	matched.responses, matched.next = responses, 0
}

// RoundTrip answers req with the next response set for its method and path.
// A request nothing was set for fails the test and returns an error: an
// unexpected call to another service is a finding, not a 404.
func (tr *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("httpclienttest: read the request body: %w", err)
		}
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()

	tr.requests = append(tr.requests, Request{
		Method: req.Method,
		URL:    cloneURL(req.URL),
		Header: req.Header.Clone(),
		Body:   body,
	})
	if err := req.Context().Err(); err != nil {
		return nil, err
	}

	// The mux matches the way a server does: on the Host, which a client
	// request only carries in its URL, and on the path a client sends,
	// which is "/" for a URL that has none.
	lookup := req.Clone(req.Context())
	if lookup.Host == "" {
		lookup.Host = req.URL.Host
	}
	if lookup.URL.Path == "" {
		lookup.URL.Path = "/"
	}
	handler, _ := tr.mux.Handler(lookup)
	matched, ok := handler.(*route)
	if !ok {
		tr.t.Errorf("httpclienttest: no response is set for %s %s", req.Method, req.URL.Path)
		return nil, fmt.Errorf("httpclienttest: no response is set for %s %s", req.Method, req.URL.Path)
	}

	response := matched.responses[matched.next]
	if matched.next < len(matched.responses)-1 {
		matched.next++
	}
	if response.Err != nil {
		return nil, response.Err
	}

	status := response.Status
	if status == 0 {
		status = http.StatusOK
	}
	header := response.Header.Clone()
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(response.Body)),
		ContentLength: int64(len(response.Body)),
		Request:       req,
	}, nil
}

// Requests returns the requests received so far, oldest first, including
// those that got an error or that nothing was set for. Each attempt of a
// request that was retried is one of them.
func (tr *Transport) Requests() []Request {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.requests)
}

func cloneURL(u *url.URL) *url.URL {
	clone := *u
	if u.User != nil {
		user := *u.User
		clone.User = &user
	}
	return &clone
}
