// Package httpclient calls other services over HTTP with the defaults every
// integration ends up needing: a timeout on every request, a cap on the
// response body, retries only where repeating a request is safe, the request
// ID sent along, and failures classified as application errors.
//
//	stripe := httpclient.New(
//	    httpclient.WithBaseURL("https://api.stripe.com"),
//	    httpclient.WithHeader("Authorization", "Bearer "+key),
//	)
//
//	var customer Customer
//	err := stripe.JSON(ctx, http.MethodGet, "/v1/customers/"+id, nil, &customer)
//
// # What an error means
//
// A response outside 2xx is an error, a *[StatusError] carrying the status
// and the start of the body:
//
//	if statusErr, ok := errors.AsType[*httpclient.StatusError](err); ok && statusErr.Status == http.StatusNotFound { ... }
//
// A failure that is the other service's (it cannot be reached, it timed out,
// it answered 429, 500, 502, 503 or 504) is [ErrUnavailable] with the detail
// as its cause, so a handler that returns it answers 503 instead of 500. Any
// other status is returned as the *StatusError alone: a 400 or a 404 from a
// dependency is this service's bug or this service's decision, and only the
// caller knows which, so left unhandled it becomes a 500. [WithRetryOn]
// changes which statuses count as the other service's failure.
//
// Errors name the method, the host and the path of the request, never its
// query string or the user in its URL: in a presigned URL those are the
// credential, and errors end up in logs.
//
// # What is retried
//
// GET, HEAD, OPTIONS, PUT and DELETE, and any request that carries an
// Idempotency-Key header, are retried on the failures listed above, waiting
// longer each time and honoring Retry-After. A POST without that header is
// never retried: the first attempt may have been applied.
//
// # When a service is down
//
// Timeouts and retries bound one call. They do not stop the next one: while
// a service is down, every call still waits for its timeout and retries.
// [WithBreaker] does: after enough failures in a row the client fails calls
// at once, with the same [ErrUnavailable], and tries the service again
// after a pause.
//
//	stripe := httpclient.New(
//	    httpclient.WithBaseURL("https://api.stripe.com"),
//	    httpclient.WithBreaker(httpclient.Breaker{OnStateChange: func(from, to httpclient.BreakerState) {
//	        logger.Warn("stripe breaker", "from", from.String(), "to", to.String())
//	    }}),
//	)
//
// # Redirects
//
// Redirects are followed as net/http does: up to ten, with the body sent
// again on 307 and 308, and a POST turned into a GET on 301, 302 and 303. A
// client that sends requests to URLs someone else chose should not follow
// them: [WithNoRedirects] returns the 3xx as a *StatusError, and
// [WithCheckRedirect] decides for each one.
//
// # URLs someone else chose
//
// A URL that comes from a user or another service (a callback, a webhook
// endpoint, a file to fetch) can name this network's own hosts: the
// database, an admin port on localhost, the cloud's metadata service.
// [WithSSRFGuard] refuses to connect to any address that is not public,
// checking the address itself once the name is resolved:
//
//	callbacks := httpclient.New(httpclient.WithSSRFGuard(), httpclient.WithNoRedirects())
//
// A refused request fails with [ErrAddressNotAllowed].
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/internal/reqid"
)

// Defaults applied when the matching option is not given.
const (
	// DefaultTimeout bounds one attempt, from connecting to the last byte of
	// the body.
	DefaultTimeout = 30 * time.Second

	// DefaultMaxResponseBytes caps a response body. Reading past it fails
	// with *http.MaxBytesError instead of filling memory.
	DefaultMaxResponseBytes = 10 << 20

	// DefaultRetries is how many times a retryable request is sent again.
	DefaultRetries = 2

	// DefaultBackoff is the wait before the first retry. Each later one
	// doubles it, up to MaxBackoff.
	DefaultBackoff = 200 * time.Millisecond

	// MaxBackoff caps the wait between attempts, including one a server asks
	// for with Retry-After.
	MaxBackoff = 10 * time.Second
)

// requestIDHeader carries the request ID to the service being called.
const requestIDHeader = "X-Request-ID"

// idempotencyHeader marks a request its server will apply at most once.
const idempotencyHeader = "Idempotency-Key"

// errorBodyLimit is how much of an error response a StatusError keeps.
const errorBodyLimit = 4 << 10

// ErrUnavailable: a service this request depends on could not be reached,
// timed out or reported it is overloaded. Its cause says which and why.
var ErrUnavailable = apperr.New(apperr.KindUnavailable, "upstream.unavailable", "a service this request depends on is not available, retry later")

// StatusError is a response with a status outside 2xx.
type StatusError struct {
	Method string

	// URL is the request's URL without its query string or user.
	URL    string
	Status int

	// Body is the start of the response body, for the log. It comes from
	// another service: never send it to a client.
	Body []byte

	// Header is the response's headers.
	Header http.Header
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: status %d", e.Method, e.URL, e.Status)
}

// Client sends requests. It is safe for concurrent use; build one per service
// called, so each has its own base URL, credentials and limits.
type Client struct {
	http     *http.Client
	baseURL  *url.URL
	header   http.Header
	maxBytes int64
	retries  int
	backoff  time.Duration
	retryOn  []int

	// guarded is the transport WithSSRFGuard asked for.
	guarded *http.Transport

	// breaker is nil without WithBreaker.
	breaker *breaker
}

// DefaultRetryOn returns the statuses that mean "not now" rather than "no":
// 429, 500, 502, 503 and 504. It is the set [WithRetryOn] replaces.
func DefaultRetryOn() []int {
	return []int{
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	}
}

// Option configures a Client.
type Option func(*Client)

// New builds a client. It panics on a wiring mistake, found at startup: a
// base URL that does not parse, or WithSSRFGuard together with
// WithTransport.
func New(opts ...Option) *Client {
	c := &Client{
		http:     &http.Client{Timeout: DefaultTimeout},
		header:   http.Header{},
		maxBytes: DefaultMaxResponseBytes,
		retries:  DefaultRetries,
		backoff:  DefaultBackoff,
		retryOn:  DefaultRetryOn(),
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.guarded != nil {
		if c.http.Transport != nil {
			// Whichever came last would win, and a guard that is silently
			// not there is worse than a process that does not start.
			panic("httpclient: WithSSRFGuard cannot be combined with WithTransport; give WithTransport a GuardedTransport")
		}
		c.http.Transport = c.guarded
	}
	if c.breaker != nil {
		// Here and not in WithBreaker: WithTimeout may come after it.
		c.breaker.probeTTL = c.breaker.cfg.Cooldown + c.http.Timeout
	}
	return c
}

// WithBaseURL resolves every request path against base, so calls name only
// the path: "https://api.example.com/v1/" plus "users" is
// "https://api.example.com/v1/users".
func WithBaseURL(base string) Option {
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		panic(fmt.Sprintf("httpclient: base URL %q must be absolute", base))
	}
	return func(c *Client) { c.baseURL = parsed }
}

// WithHeader sends a header on every request, unless the request sets it.
func WithHeader(name, value string) Option {
	return func(c *Client) { c.header.Set(name, value) }
}

// WithTimeout bounds each attempt. The request's context still applies, and
// whichever ends first wins.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) { c.http.Timeout = d }
}

// WithMaxResponseBytes caps the response body.
func WithMaxResponseBytes(n int64) Option {
	return func(c *Client) { c.maxBytes = n }
}

// WithRetries sets how many times a retryable request is sent again. Zero
// turns retries off.
func WithRetries(n int) Option {
	return func(c *Client) { c.retries = n }
}

// WithBackoff sets the wait before the first retry.
func WithBackoff(d time.Duration) Option {
	return func(c *Client) { c.backoff = d }
}

// WithRetryOn replaces the statuses that are the other service's failure:
// a request that is safe to repeat is retried on them, and the error is
// [ErrUnavailable]. The default is [DefaultRetryOn]. Leave out 500 for a
// service whose 500 means the request itself can never succeed:
//
//	httpclient.WithRetryOn(429, 502, 503, 504)
func WithRetryOn(statuses ...int) Option {
	return func(c *Client) { c.retryOn = statuses }
}

// WithNoRedirects stops the client from following redirects: a 3xx is
// returned as a *[StatusError], with the Location in its Header. Use it when
// the URL comes from someone else (a presigned upload, a callback), so that
// a host allowed by the caller cannot send the request, and its body,
// somewhere else.
func WithNoRedirects() Option {
	return WithCheckRedirect(func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse })
}

// WithCheckRedirect decides whether each redirect is followed, as
// http.Client.CheckRedirect does: req is the request about to be sent and
// via the ones already made. An error stops the call and is returned as the
// cause of [ErrUnavailable]; http.ErrUseLastResponse returns the 3xx as a
// *[StatusError] instead.
func WithCheckRedirect(check func(req *http.Request, via []*http.Request) error) Option {
	return func(c *Client) { c.http.CheckRedirect = check }
}

// WithTransport replaces the transport, for a proxy, custom TLS or tracing.
// A client that needs the SSRF guard as well wraps a [GuardedTransport].
func WithTransport(rt http.RoundTripper) Option {
	return func(c *Client) { c.http.Transport = rt }
}

// Do sends req and returns its response when the status is 2xx. The caller
// must close the body, which fails with *http.MaxBytesError past the cap.
// Build req with http.NewRequestWithContext: its context bounds the whole
// call, retries and waits included.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	c.prepare(req)

	if err := ctx.Err(); err != nil {
		// Over before it was sent: nothing to ask the breaker, and nothing
		// the other service did. Whoever takes a request closes its body.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%s %s: %w", req.Method, safeURL(req.URL), err)
	}

	// lastErr is what the previous attempt failed with.
	var lastErr error
	for attempt := 0; ; attempt++ {
		sent, allowed := c.breaker.allow()
		if !allowed {
			// Whoever takes a request closes its body, sent or not.
			if req.Body != nil {
				_ = req.Body.Close()
			}
			if lastErr != nil {
				// The breaker opened while this call was retrying: what
				// its own attempt failed with says more.
				return nil, lastErr
			}
			return nil, ErrUnavailable.WithCause(fmt.Errorf("%s %s: %w", req.Method, safeURL(req.URL), ErrBreakerOpen))
		}

		resp, err := c.attempt(req, sent)

		var (
			wait time.Duration
			// open: this attempt left the breaker open, so no retry of
			// this call would be sent.
			open bool
		)
		switch {
		case err != nil && ctx.Err() != nil:
			// The caller gave up, which says nothing about the other
			// service, or its deadline ended the wait for an answer,
			// which does.
			result := outcomeNone
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				result = outcomeFailure
			}
			c.breaker.done(sent, result)
			return nil, fmt.Errorf("%s %s: %w", req.Method, safeURL(req.URL), ctx.Err())
		case errors.Is(err, ErrAddressNotAllowed):
			// Refused here, not by the other service: no retry changes
			// it, and it is not a 503.
			c.breaker.done(sent, outcomeNone)
			return nil, fmt.Errorf("%s %s: %w", req.Method, safeURL(req.URL), withoutURL(err))
		case err != nil:
			// net/http returns a response with the error only when it
			// stopped at a redirect: the service answered, and the
			// refusal is this client's.
			result := outcomeFailure
			if resp != nil {
				result = outcomeNone
			}
			open = c.breaker.done(sent, result)
			err = ErrUnavailable.WithCause(fmt.Errorf("%s %s: %w", req.Method, safeURL(req.URL), withoutURL(err)))
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			c.breaker.done(sent, outcomeSuccess)
			resp.Body = http.MaxBytesReader(nil, resp.Body, c.maxBytes)
			return resp, nil
		default:
			statusErr := newStatusError(req, resp)
			if !slices.Contains(c.retryOn, resp.StatusCode) {
				// It answered, and the answer is about this request.
				c.breaker.done(sent, outcomeSuccess)
				return nil, statusErr
			}
			// A 429 asks for fewer calls: the service is not down.
			result := outcomeNone
			if resp.StatusCode >= http.StatusInternalServerError {
				result = outcomeFailure
			}
			open = c.breaker.done(sent, result)
			wait = retryAfter(resp.Header)
			err = ErrUnavailable.WithCause(statusErr)
		}

		if attempt >= c.retries || !canRetry(req) || open {
			return nil, err
		}
		if wait == 0 {
			wait = c.backoffFor(attempt)
		}
		if sleepErr := sleep(ctx, min(wait, MaxBackoff)); sleepErr != nil {
			return nil, err
		}
		if req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return nil, err
			}
			req.Body = body
		}
		lastErr = err
	}
}

// attempt sends req once. The breaker hears of the attempt from Do; if the
// transport panics it hears from here, so a probe that never came back does
// not leave the breaker waiting for it.
func (c *Client) attempt(req *http.Request, sent permit) (*http.Response, error) {
	returned := false
	defer func() {
		if !returned {
			c.breaker.done(sent, outcomeNone)
		}
	}()

	resp, err := c.http.Do(req)
	returned = true
	return resp, err
}

// JSON sends in as a JSON body (none when in is nil) and decodes a JSON
// response into out (ignored when out is nil). path is resolved against the
// base URL. It returns the errors Do does.
func (c *Client) JSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request body: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if out == nil {
		// Read to the end so the connection can be reused.
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", req.Method, safeURL(req.URL), err)
	}
	return nil
}

// prepare resolves the URL against the base and adds the client's headers
// and the request ID.
func (c *Client) prepare(req *http.Request) {
	if c.baseURL != nil && !req.URL.IsAbs() {
		// A base of ".../v1" and a path of "/users" should meet at
		// ".../v1/users", which ResolveReference alone would not do.
		base := *c.baseURL
		base.Path = strings.TrimSuffix(base.Path, "/") + "/"
		ref := *req.URL
		ref.Path = strings.TrimPrefix(ref.Path, "/")
		req.URL = base.ResolveReference(&ref)
		req.Host = ""
	}

	for name, values := range c.header {
		if req.Header.Get(name) == "" {
			req.Header[name] = values
		}
	}
	if id := reqid.From(req.Context()); id != "" && req.Header.Get(requestIDHeader) == "" {
		req.Header.Set(requestIDHeader, id)
	}
}

// backoffFor is the wait before retry number attempt+1: the base doubled per
// attempt, with up to half of it taken off at random so clients that failed
// together do not retry together.
func (c *Client) backoffFor(attempt int) time.Duration {
	wait := min(c.backoff<<attempt, MaxBackoff)
	if wait <= 0 {
		return 0
	}
	return wait - rand.N(wait/2+1) //nolint:gosec // G404: jitter spreads retries out, it guards nothing
}

func newStatusError(req *http.Request, resp *http.Response) *StatusError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
	_ = resp.Body.Close()

	return &StatusError{
		Method: req.Method,
		URL:    safeURL(req.URL),
		Status: resp.StatusCode,
		Body:   body,
		Header: resp.Header,
	}
}

// safeURL is u as it may appear in an error or a log: without its query
// string, fragment and user, any of which may be a credential.
func safeURL(u *url.URL) string {
	safe := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return safe.String()
}

// withoutURL unwraps the *url.Error that net/http returns, whose message
// repeats the whole URL, and keeps what went wrong.
func withoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

// canRetry reports whether sending req again cannot apply it twice, and its
// body can be sent again.
func canRetry(req *http.Request) bool {
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		return false
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	return req.Header.Get(idempotencyHeader) != ""
}

// retryAfter reads a Retry-After header, in seconds or as a date. Zero means
// it is missing or unreadable.
func retryAfter(header http.Header) time.Duration {
	value := header.Get("Retry-After")
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}

// sleep waits d, or returns early with the context's error.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
