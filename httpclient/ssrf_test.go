package httpclient_test

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/httpclient"
)

var loopback = httpclient.AllowNetworks(netip.MustParsePrefix("127.0.0.1/32"))

// The test server listens on 127.0.0.1: exactly what a guarded client must
// not reach.
func TestAGuardedClientDoesNotReachAPrivateAddress(t *testing.T) {
	t.Parallel()
	srv, calls := server(t, status(http.StatusOK))
	client := fast(httpclient.WithSSRFGuard())

	urls := map[string]string{
		"an IP in the URL":                 srv.URL + "/admin?token=secret",
		"a name that resolves to loopback": strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/admin",
	}
	for name, url := range urls {
		err := client.JSON(t.Context(), http.MethodGet, url, nil, nil)
		if !errors.Is(err, httpclient.ErrAddressNotAllowed) {
			t.Errorf("%s: JSON() = %v, want ErrAddressNotAllowed", name, err)
		}
		// Unhandled, it is this service's bug, a 500: not a 503 that
		// invites a retry, and not a declared error a client would read.
		if _, declared := errors.AsType[*apperr.Error](err); declared {
			t.Errorf("%s: JSON() = %v, want no application error", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error carries the query string: %v", name, err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("the server received %d requests, want 0", got)
	}
}

func TestAGuardedClientReachesAnAllowedNetwork(t *testing.T) {
	t.Parallel()
	srv, calls := server(t, status(http.StatusNoContent))
	client := fast(httpclient.WithSSRFGuard(loopback))

	if err := client.JSON(t.Context(), http.MethodGet, srv.URL, nil, nil); err != nil {
		t.Fatalf("JSON() = %v, want the allowed address to be reached", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("the server received %d requests, want 1", got)
	}
}

// The check is on each connection, so an allowed host cannot send the
// request on to one that is not.
func TestAGuardedClientDoesNotFollowARedirectToAPrivateAddress(t *testing.T) {
	t.Parallel()
	srv, calls := server(t, func(w http.ResponseWriter, r *http.Request) {
		// 127.0.0.2 is loopback too, and outside the allowed /32.
		http.Redirect(w, r, "http://127.0.0.2:9/latest/meta-data", http.StatusFound)
	})
	client := fast(httpclient.WithSSRFGuard(loopback))

	err := client.JSON(t.Context(), http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, httpclient.ErrAddressNotAllowed) {
		t.Errorf("JSON() = %v, want ErrAddressNotAllowed for the redirect's target", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("the first server received %d requests, want 1: a refusal is not retried", got)
	}
}

// counting is a transport around another, as tracing's is.
type counting struct {
	base  http.RoundTripper
	calls atomic.Int32
}

func (c *counting) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.base.RoundTrip(req)
}

func TestAGuardedTransportCanBeWrapped(t *testing.T) {
	t.Parallel()
	srv, calls := server(t, status(http.StatusOK))
	wrapped := &counting{base: httpclient.GuardedTransport()}
	client := fast(httpclient.WithTransport(wrapped))

	err := client.JSON(t.Context(), http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, httpclient.ErrAddressNotAllowed) {
		t.Errorf("JSON() = %v, want ErrAddressNotAllowed", err)
	}
	if got := wrapped.calls.Load(); got != 1 {
		t.Errorf("the request was sent %d times, want 1: a refusal is not retried", got)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("the server received %d requests, want 0", got)
	}
}

// Whichever option came last would win. A guard that is silently missing is
// found at startup instead.
func TestTheGuardAndACustomTransportAreAWiringMistake(t *testing.T) {
	t.Parallel()

	tests := map[string]func(){
		"the guard, then a transport": func() {
			httpclient.New(httpclient.WithSSRFGuard(), httpclient.WithTransport(http.DefaultTransport))
		},
		"a transport, then the guard": func() {
			httpclient.New(httpclient.WithTransport(http.DefaultTransport), httpclient.WithSSRFGuard())
		},
		"a network that is not valid": func() {
			httpclient.AllowNetworks(netip.Prefix{})
		},
		"a network wider than the IPv4-mapped range": func() {
			httpclient.DenyNetworks(netip.MustParsePrefix("::ffff:0:0/80"))
		},
	}
	for name, build := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if recover() == nil {
					t.Error("it did not panic")
				}
			}()
			build()
		})
	}
}
