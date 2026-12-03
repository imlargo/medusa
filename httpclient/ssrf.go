package httpclient

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// ErrAddressNotAllowed is the cause of a request the SSRF guard refused: the
// host resolved to an address that is not public and not in the allow list.
// It is not an application error: the code that took the URL from someone
// else decides what to tell them, and left unhandled it becomes a 500, never
// a message with the address in it.
//
//	if errors.Is(err, httpclient.ErrAddressNotAllowed) {
//	    return ErrCallbackURLNotAllowed
//	}
var ErrAddressNotAllowed = errors.New("httpclient: address not allowed")

// WithSSRFGuard makes the client refuse to connect to an address that is not
// public: loopback, private and carrier-grade NAT ranges, link-local ones
// (the cloud metadata address, 169.254.169.254, among them), unique local
// IPv6, multicast, the unspecified address and the reserved ranges, in any
// spelling, IPv4-mapped IPv6 included. Use it on every client that sends
// requests to URLs someone else chose (a callback, a webhook endpoint, a
// file to fetch), together with [WithNoRedirects] unless redirects are
// needed.
//
// The check is made on the address the connection is about to be opened to,
// after the name was resolved, for every connection: the first request, each
// redirect and each retry. A name that resolves to a public address when it
// is validated and to a private one when it is used (DNS rebinding) is
// therefore refused. A refused request fails with [ErrAddressNotAllowed] and
// is not retried.
//
// allow lists networks that are reachable anyway: an internal service the
// client is meant to call, or the loopback address in a test.
//
//	httpclient.WithSSRFGuard(netip.MustParsePrefix("10.20.0.0/16"))
//
// The guard is the dialer of the client's own transport, so it cannot be
// combined with [WithTransport]: New panics on both. To wrap the transport
// (tracing, a custom TLS configuration), give WithTransport a
// [GuardedTransport].
func WithSSRFGuard(allow ...netip.Prefix) Option {
	transport := GuardedTransport(allow...)
	return func(c *Client) { c.guard = transport }
}

// GuardedTransport returns a transport that refuses the addresses
// [WithSSRFGuard] refuses, for a client whose transport is wrapped or tuned:
//
//	httpclient.WithTransport(tracing.Transport(httpclient.GuardedTransport()))
//
// It is configured like http.DefaultTransport except that it ignores the
// proxy of the environment: through a proxy the dialer would see the
// proxy's address, and the proxy, not this process, would open the
// connection to the target. Setting its Proxy gives up the guard. It panics
// on an allow prefix that is not valid.
func GuardedTransport(allow ...netip.Prefix) *http.Transport {
	guard := newGuard(allow)
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   guard.control,
	}
	return &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// guard decides which addresses a connection may be opened to.
type guard struct {
	allow []netip.Prefix
}

func newGuard(allow []netip.Prefix) guard {
	normalized := make([]netip.Prefix, len(allow))
	for i, prefix := range allow {
		if !prefix.IsValid() {
			panic(fmt.Sprintf("httpclient: allow prefix %d of the SSRF guard is not valid", i))
		}
		// Addresses are compared unmapped, so ::ffff:10.0.0.0/104 is 10.0.0.0/8.
		if addr := prefix.Addr(); addr.Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(addr.Unmap(), prefix.Bits()-96)
		}
		normalized[i] = prefix.Masked()
	}
	return guard{allow: normalized}
}

// control is the dialer's Control hook. It runs after the name is resolved
// and before the socket connects, so address is the IP the connection would
// reach, whatever the URL said.
func (g guard) control(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %q is not an IP address and port", ErrAddressNotAllowed, address)
	}
	if !g.allows(addrPort.Addr()) {
		return ErrAddressNotAllowed
	}
	return nil
}

func (g guard) allows(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	for _, prefix := range g.allow {
		if prefix.Contains(addr) {
			return true
		}
	}
	return isPublic(addr)
}

// notPublic are the ranges that are not global unicast and that netip.Addr
// has no method for.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // this network
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, and broadcast
	netip.MustParsePrefix("::/96"),           // IPv4-compatible, deprecated
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 for local use
	netip.MustParsePrefix("100::/64"),        // discard only
	netip.MustParsePrefix("2001::/32"),       // Teredo
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("fec0::/10"),       // site-local, deprecated
}

var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// isPublic reports whether addr, unmapped and without a zone, is a global
// unicast address.
func isPublic(addr netip.Addr) bool {
	// An IPv6 address that a gateway translates to an IPv4 one reaches that
	// IPv4 address: it is as public as the address inside it.
	if inner, ok := embeddedIPv4(addr); ok {
		addr = inner
	}

	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() {
		return false
	}
	for _, prefix := range notPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// embeddedIPv4 returns the IPv4 address inside a NAT64 (64:ff9b::/96) or
// 6to4 (2002::/16) address.
func embeddedIPv4(addr netip.Addr) (netip.Addr, bool) {
	raw := addr.As16()
	switch {
	case nat64.Contains(addr):
		return netip.AddrFrom4([4]byte(raw[12:16])), true
	case sixToFour.Contains(addr):
		return netip.AddrFrom4([4]byte(raw[2:6])), true
	}
	return netip.Addr{}, false
}
