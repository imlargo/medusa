package httpclient

import (
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestGuardRefusesEveryAddressThatIsNotPublic(t *testing.T) {
	t.Parallel()
	guarded := &guard{}

	refused := map[string]string{
		"loopback":                        "127.0.0.1",
		"loopback, another address":       "127.8.9.10",
		"IPv6 loopback":                   "::1",
		"unspecified":                     "0.0.0.0",
		"IPv6 unspecified":                "::",
		"this network":                    "0.1.2.3",
		"private, 10/8":                   "10.0.0.5",
		"private, 172.16/12":              "172.31.255.254",
		"private, 192.168/16":             "192.168.1.1",
		"cloud metadata":                  "169.254.169.254",
		"link-local":                      "169.254.0.1",
		"IPv6 link-local":                 "fe80::1",
		"IPv6 link-local with a zone":     "fe80::1%eth0",
		"carrier-grade NAT":               "100.64.0.1",
		"carrier-grade NAT, the last one": "100.127.255.255",
		"unique local IPv6":               "fd12:3456:789a::1",
		"site-local IPv6":                 "fec0::1",
		"multicast":                       "224.0.0.1",
		"IPv6 multicast":                  "ff02::1",
		"broadcast":                       "255.255.255.255",
		"reserved":                        "240.0.0.1",
		"benchmarking":                    "198.18.0.1",
		"documentation":                   "192.0.2.1",
		"IPv6 documentation":              "2001:db8::1",
		"IPv4-mapped loopback":            "::ffff:127.0.0.1",
		"IPv4-mapped private":             "::ffff:10.0.0.5",
		"IPv4-mapped metadata":            "::ffff:169.254.169.254",
		"IPv4-compatible loopback":        "::127.0.0.1",
		"NAT64 of a private address":      "64:ff9b::a00:5",
		"NAT64 of the metadata address":   "64:ff9b::a9fe:a9fe",
		"NAT64 for local use":             "64:ff9b:1::a00:5",
		"6to4 of a private address":       "2002:a00:5::1",
		"6to4 of loopback":                "2002:7f00:1::1",
		"Teredo":                          "2001:0:4136:e378:8000:63bf:3fff:fdd2",
		"discard only":                    "100::1",
		"Azure's platform address":        "168.63.129.16",
		"6to4 relays":                     "192.88.99.1",
		"IPv6 benchmarking":               "2001:2::1",
		"ORCHID":                          "2001:20::1",
		"an IETF protocol assignment":     "2001:1::1",
		"IPv6 documentation, the new one": "3fff::1",
		"SRv6 identifiers":                "5f00::1",
		"IPv4-translated":                 "::ffff:0:7f00:1",
		"IPv6 that is not assigned":       "4000::1",
		"IPv6 that is not assigned, low":  "1::1",
	}
	for name, ip := range refused {
		err := guarded.control("tcp", net.JoinHostPort(ip, "443"), nil)
		if !errors.Is(err, ErrAddressNotAllowed) {
			t.Errorf("%s (%s): control() = %v, want ErrAddressNotAllowed", name, ip, err)
		}
	}

	allowed := map[string]string{
		"a public address":                 "93.184.215.14",
		"just below 10/8":                  "9.255.255.255",
		"just above 172.16/12":             "172.32.0.1",
		"just below carrier-grade NAT":     "100.63.255.255",
		"just above carrier-grade NAT":     "100.128.0.1",
		"just above link-local":            "169.255.0.1",
		"a public IPv6 address":            "2606:4700:4700::1111",
		"IPv4-mapped public":               "::ffff:93.184.215.14",
		"NAT64 of a public address":        "64:ff9b::5db8:d70e",
		"6to4 of a public address":         "2002:5db8:d70e::1",
		"just above the IETF assignments":  "2001:200::1",
		"the first global unicast address": "2000::1",
	}
	for name, ip := range allowed {
		if err := guarded.control("tcp", net.JoinHostPort(ip, "443"), nil); err != nil {
			t.Errorf("%s (%s): control() = %v, want it allowed", name, ip, err)
		}
	}

	// The dialer always hands over an IP and a port. Anything else is
	// refused rather than guessed at.
	for _, address := range []string{"example.com:443", "127.0.0.1", ""} {
		if err := guarded.control("tcp", address, nil); !errors.Is(err, ErrAddressNotAllowed) {
			t.Errorf("control(%q) = %v, want ErrAddressNotAllowed", address, err)
		}
	}
}

func TestGuardAllowsAndDeniesTheListedNetworks(t *testing.T) {
	t.Parallel()
	guarded := &guard{}
	AllowNetworks(
		netip.MustParsePrefix("10.20.0.0/16"),
		netip.MustParsePrefix("10.30.1.7/24"), // not masked: the network counts
		netip.MustParsePrefix("::ffff:192.168.5.0/120"),
		netip.MustParsePrefix("fd00:1::/32"),
	)(guarded)
	DenyNetworks(
		netip.MustParsePrefix("10.20.9.0/24"),        // inside an allowed network
		netip.MustParsePrefix("203.0.114.0/24"),      // public, and this deployment's own
		netip.MustParsePrefix("2600:1f18:1234::/56"), // global IPv6 of an internal network
	)(guarded)

	tests := []struct {
		ip      string
		allowed bool
	}{
		{"10.20.3.4", true},
		{"::ffff:10.20.3.4", true},
		{"10.21.0.1", false},
		{"10.30.1.200", true},
		{"10.30.2.1", false},
		{"192.168.5.9", true},
		{"192.168.6.9", false},
		{"fd00:1:2::3", true},
		{"fd00:2::1", false},
		{"127.0.0.1", false},
		{"93.184.215.14", true},

		// An allowed IPv4 network reached through NAT64, as on an IPv6-only
		// network with DNS64.
		{"64:ff9b::a14:304", true},
		{"64:ff9b::a15:1", false},

		// Denied wins, over allowed and over public, in either form.
		{"10.20.9.1", false},
		{"64:ff9b::a14:901", false},
		{"203.0.114.7", false},
		{"64:ff9b::cb00:7207", false},
		{"2600:1f18:1234:5::1", false},
		{"2600:1f18:1334::1", true},
	}
	for _, tt := range tests {
		err := guarded.control("tcp", net.JoinHostPort(tt.ip, "8080"), nil)
		if tt.allowed && err != nil {
			t.Errorf("%s: control() = %v, want it allowed", tt.ip, err)
		}
		if !tt.allowed && !errors.Is(err, ErrAddressNotAllowed) {
			t.Errorf("%s: control() = %v, want ErrAddressNotAllowed", tt.ip, err)
		}
	}
}
