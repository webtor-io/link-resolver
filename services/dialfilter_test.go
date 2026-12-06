package services

import (
	"errors"
	"net/netip"
	"testing"
)

// Copied from magnet2torrent bfc07d4 server/dialfilter_test.go:22-78.
func TestIsLocalNetworkAddr(t *testing.T) {
	refused := []string{
		"127.0.0.1", "127.255.255.254", "::1",
		"10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.0.1",
		"169.254.169.254", "169.254.0.1", "fe80::1", "fe80::1%eth0",
		"0.0.0.0", "::", "::%eth0",
		"224.0.0.1", "239.255.255.250", "ff02::1",
		"100.64.0.0", "100.127.255.255",
		"fc00::1", "fd12:3456::1",
		// IPv4-mapped forms reach the IPv4 address.
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254",
		"::ffff:0.0.0.0", "::ffff:100.64.0.1", "::ffff:224.0.0.1",
		// "This network", reserved and broadcast.
		"0.0.0.1", "0.255.255.255", "240.0.0.1", "254.255.255.255", "255.255.255.255",
		// Site-local, deprecated.
		"fec0::1", "feff:ffff::1",
		// NAT64 local-use (RFC 8215): the whole /48, whatever it carries and
		// wherever. 64:ff9b:1:a01:2:300:c000:201 has 10.1.2.3 at the /48
		// offset (bits 48-63 and 72-87) and a public address in the low 32 bits.
		"64:ff9b:1::", "64:ff9b:1::a00:1", "64:ff9b:1::c000:201",
		"64:ff9b:1:a01:2:300:c000:201", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff",
		// NAT64 (well-known prefix), 6to4 and IPv4-compatible forms are
		// judged by the IPv4 address they carry. The low 32 bits of the first
		// 6to4 one are public, so only the right offset refuses it.
		"64:ff9b::7f00:1", "64:ff9b::a00:1", "64:ff9b::a9fe:a9fe", "64:ff9b::6440:1",
		"2002:a00:1::c000:201", "2002:7f00:1::", "2002:a9fe:a9fe::1",
		"::7f00:1", "::a00:1", "::a9fe:a9fe",
	}
	allowed := []string{
		"192.0.2.1", "198.51.100.1", "203.0.113.1", "2001:db8::1",
		// Just outside the refused ranges.
		"100.63.255.255", "100.128.0.0", "172.15.255.255", "172.32.0.0",
		"169.253.255.255", "126.255.255.255", "::ffff:192.0.2.1",
		"1.0.0.0", "223.255.255.255",
		// A public IPv4 address carried in IPv6; the 6to4 one has a local
		// address in its low 32 bits, which are not where 6to4 carries it.
		"64:ff9b::c000:201", "2002:c000:201::a00:1", "::c000:201",
		// Just outside the NAT64 prefixes: 10.1.2.3 in the low 32 bits is not
		// reached outside the /96, and the local-use /48 ends on both sides.
		"64:ff9b::1:a01:203", "64:ff9b:0:ffff:ffff:ffff:a01:203", "64:ff9b:2::a01:203",
	}
	for _, s := range refused {
		if !isLocalNetworkAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s: allowed, want refused", s)
		}
	}
	for _, s := range allowed {
		if isLocalNetworkAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s: refused, want allowed", s)
		}
	}
	// An unset address means this host to the kernel.
	if !isLocalNetworkAddr(netip.Addr{}) {
		t.Error("zero Addr: allowed, want refused")
	}
}

func TestResolverControl(t *testing.T) {
	for _, addr := range []string{"192.0.2.1:443", "192.0.2.1:80", "[2001:db8::1]:443"} {
		if err := resolverControl("tcp", addr, nil); err != nil {
			t.Errorf("%s: %v, want allowed", addr, err)
		}
	}
	for _, addr := range []string{
		"192.0.2.1:8443", // a public address on another port
		"127.0.0.1:443", "10.0.0.1:443", "172.16.0.1:80", "169.254.169.254:80",
		"[::1]:443", "[::ffff:10.0.0.1]:80", "100.64.0.1:80", "[fe80::1]:443",
		"not an address",
	} {
		if err := resolverControl("tcp", addr, nil); !errors.Is(err, errResolverAddress) {
			t.Errorf("%s: %v, want errResolverAddress", addr, err)
		}
	}
}
