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
// IPv6, multicast, the unspecified address and the ranges reserved for
// protocols, documentation and benchmarks, in any spelling, IPv4-mapped IPv6
// included. Use it on every client that sends requests to URLs someone else
// chose (a callback, a webhook endpoint, a file to fetch), together with
// [WithNoRedirects] unless redirects are needed.
//
// The check is made on the address the connection is about to be opened to,
// after the name was resolved, for every connection: the first request, each
// redirect and each retry. A name that resolves to a public address when it
// is validated and to a private one when it is used (DNS rebinding) is
// therefore refused. A refused request fails with [ErrAddressNotAllowed] and
// is not retried. When a name resolves to several addresses, the refused
// ones are skipped and the others tried.
//
// The guard knows which addresses are private everywhere. It cannot know
// which public ones are this deployment's own: hosts with global IPv6
// addresses in a cloud network, a NAT64 prefix of the operator's. List those
// with [DenyNetworks]. [AllowNetworks] lists what stays reachable: an
// internal service the client is meant to call, a local object store in
// development.
//
//	httpclient.WithSSRFGuard(
//	    httpclient.AllowNetworks(netip.MustParsePrefix("10.20.0.0/16")),
//	    httpclient.DenyNetworks(netip.MustParsePrefix("2600:1f18:1234::/56")),
//	)
//
// The guard is the dialer of the client's own transport, so it cannot be
// combined with [WithTransport]: New panics on both. To wrap the transport
// (tracing), give WithTransport a [GuardedTransport]. Like it, WithSSRFGuard
// panics on a network that is not valid.
func WithSSRFGuard(opts ...GuardOption) Option {
	transport := GuardedTransport(opts...)
	return func(c *Client) { c.guarded = transport }
}

// GuardedTransport returns a transport that refuses the addresses
// [WithSSRFGuard] refuses, for a client whose transport is wrapped or tuned:
//
//	httpclient.WithTransport(tracing.Transport(httpclient.GuardedTransport()))
//
// It is configured like http.DefaultTransport except that it ignores the
// proxy of the environment: through a proxy the dialer would see the
// proxy's address, and the proxy, not this process, would open the
// connection to the target. The guard is its DialContext: setting Proxy,
// DialContext, DialTLSContext or DialTLS gives it up, and TLSClientConfig
// does not. It panics on a network that is not valid.
func GuardedTransport(opts ...GuardOption) *http.Transport {
	var g guard
	for _, opt := range opts {
		opt(&g)
	}
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   g.control,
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

// GuardOption configures the SSRF guard.
type GuardOption func(*guard)

// AllowNetworks lets the guard connect to addresses in networks that it
// would refuse: an internal service, the loopback address in a test.
func AllowNetworks(networks ...netip.Prefix) GuardOption {
	networks = normalize(networks)
	return func(g *guard) { g.allow = append(g.allow, networks...) }
}

// DenyNetworks makes the guard refuse addresses in networks that it would
// let through because they are public: the deployment's own public or
// global IPv6 ranges. A network that is both allowed and denied is denied.
func DenyNetworks(networks ...netip.Prefix) GuardOption {
	networks = normalize(networks)
	return func(g *guard) { g.deny = append(g.deny, networks...) }
}

// normalize returns networks in the form addresses are compared in:
// masked, and as IPv4 when written IPv4-mapped (::ffff:10.0.0.0/104 is
// 10.0.0.0/8). It panics on one that is not valid.
func normalize(networks []netip.Prefix) []netip.Prefix {
	normalized := make([]netip.Prefix, len(networks))
	for i, network := range networks {
		if !network.IsValid() {
			panic(fmt.Sprintf("httpclient: network %d given to the SSRF guard is not valid", i))
		}
		if addr := network.Addr(); addr.Is4In6() {
			if network.Bits() < 96 {
				panic(fmt.Sprintf("httpclient: the SSRF guard cannot take %s, wider than the IPv4-mapped range; write it as IPv4", network))
			}
			network = netip.PrefixFrom(addr.Unmap(), network.Bits()-96)
		}
		normalized[i] = network.Masked()
	}
	return normalized
}

// guard decides which addresses a connection may be opened to.
type guard struct {
	allow []netip.Prefix
	deny  []netip.Prefix
}

// control is the dialer's Control hook. It runs after the name is resolved
// and before the socket connects, so address is the IP the connection would
// reach, whatever the URL said.
func (g *guard) control(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %q is not an IP address and port", ErrAddressNotAllowed, address)
	}
	if !g.allows(addrPort.Addr()) {
		return ErrAddressNotAllowed
	}
	return nil
}

func (g *guard) allows(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")

	// An IPv6 address that a gateway translates to an IPv4 one reaches that
	// IPv4 address: it is judged as the address inside it, and a network
	// listed for either form counts.
	inner, translated := embeddedIPv4(addr)

	if contains(g.deny, addr) || translated && contains(g.deny, inner) {
		return false
	}
	if contains(g.allow, addr) || translated && contains(g.allow, inner) {
		return true
	}
	if translated {
		return isPublic(inner)
	}
	return isPublic(addr)
}

func contains(networks []netip.Prefix, addr netip.Addr) bool {
	for _, network := range networks {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

// globalUnicastV6 is the only part of IPv6 that is assigned to hosts on the
// internet. Everything outside it is local, reserved or not assigned.
var globalUnicastV6 = netip.MustParsePrefix("2000::/3")

// notPublic are the ranges inside the global unicast space that are not
// hosts on the internet, and that netip.Addr has no method for.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),        // this network
	netip.MustParsePrefix("100.64.0.0/10"),    // carrier-grade NAT
	netip.MustParsePrefix("168.63.129.16/32"), // Azure's platform address, reachable only from inside a VM
	netip.MustParsePrefix("192.0.0.0/24"),     // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),     // documentation
	netip.MustParsePrefix("192.88.99.0/24"),   // 6to4 relays, deprecated
	netip.MustParsePrefix("198.18.0.0/15"),    // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"),  // documentation
	netip.MustParsePrefix("203.0.113.0/24"),   // documentation
	netip.MustParsePrefix("240.0.0.0/4"),      // reserved, and broadcast
	netip.MustParsePrefix("2001::/23"),        // IETF protocol assignments: Teredo, ORCHID, benchmarking
	netip.MustParsePrefix("2001:db8::/32"),    // documentation
	netip.MustParsePrefix("3fff::/20"),        // documentation
}

var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// isPublic reports whether addr, unmapped and without a zone, is an address
// of a host on the internet.
func isPublic(addr netip.Addr) bool {
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() {
		return false
	}
	if addr.Is6() && !globalUnicastV6.Contains(addr) {
		return false
	}
	return !contains(notPublic, addr)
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
