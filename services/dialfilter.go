package services

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// The addresses the resolver dials come from the request: a post's address,
// its redirects and the CDN addresses the engine answers. Without a filter a
// request makes the pod connect wherever it says: to itself, into the
// cluster, to the metadata endpoint at 169.254.169.254. Only public
// addresses on ports 80 and 443 pass, and there is no exception for a
// private network: a platform is never on one.

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

var errResolverAddress = errors.New("address refused: not a public address on port 80 or 443")

// Copied from magnet2torrent bfc07d4 server/dialfilter.go:32-90. The remark
// in isLocalNetworkAddr that the hooks map what they cannot parse to the
// zero address is m2t's: here resolverControl refuses such an address itself.

// localPrefixes are the non-public ranges the netip predicates do not cover.
// None is routed on the internet, so a route to one, if any, is a local one.
var localPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // shared address space, CGNAT (RFC 6598)
	netip.MustParsePrefix("0.0.0.0/8"),     // "this network" (RFC 1122)
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved, and 255.255.255.255 broadcast
	netip.MustParsePrefix("fec0::/10"),     // site-local, deprecated (RFC 3879)
	// NAT64 local-use (RFC 8215), refused whole rather than judged by the
	// IPv4 address it carries: IANA marks the whole /48 as not globally
	// reachable, and an operator may carve any prefix out of it, which puts
	// the IPv4 address at a different offset (RFC 6052), so no one reading
	// of it is right for every translator.
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// ipv4In6 are the IPv6 forms that carry an IPv4 address, with the offset of
// its 4 bytes: a NAT64 gateway, a 6to4 relay or a dual stack delivers the
// packet to that IPv4 address, so it is the one to judge.
var ipv4In6 = []struct {
	prefix netip.Prefix
	at     int
}{
	{netip.MustParsePrefix("64:ff9b::/96"), 12}, // NAT64 well-known prefix (RFC 6052)
	{netip.MustParsePrefix("2002::/16"), 2},     // 6to4 (RFC 3056)
	{netip.MustParsePrefix("::/96"), 12},        // IPv4-compatible (RFC 4291, deprecated)
}

// isLocalNetworkAddr reports whether a connection to ip would stay on this
// host or its networks rather than reach the internet.
func isLocalNetworkAddr(ip netip.Addr) bool {
	// ::ffff:a.b.c.d reaches a.b.c.d, and IsUnspecified and Prefix.Contains
	// do not unmap on their own; nor does IsUnspecified ignore a zone, and
	// Prefix.Contains never matches a zoned address.
	ip = ip.Unmap().WithZone("")
	// An unset address is this host to the kernel; the hooks below also map
	// what they cannot parse to it.
	if !ip.IsValid() ||
		ip.IsLoopback() ||
		ip.IsPrivate() || // RFC 1918 and IPv6 ULA (fc00::/7)
		ip.IsLinkLocalUnicast() ||
		ip.IsUnspecified() ||
		ip.IsMulticast() {
		return true
	}
	for _, p := range localPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	// After the checks above, so that :: and ::1, inside ::/96, are judged as
	// what they are. The IPv4 address matches no IPv6 prefix: one level deep.
	for _, e := range ipv4In6 {
		if e.prefix.Contains(ip) {
			b := ip.As16()
			return isLocalNetworkAddr(netip.AddrFrom4([4]byte(b[e.at : e.at+4])))
		}
	}
	return false
}

// resolverControl is a net.Dialer Control hook. It runs after name
// resolution, right before connect, so it judges the address actually
// dialled: every address a host name resolves to, and the target of every
// redirect. An address that does not parse is refused.
func resolverControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || (ap.Port() != 80 && ap.Port() != 443) || isLocalNetworkAddr(ap.Addr()) {
		return errResolverAddress
	}
	return nil
}

var filteredDial dialFunc = (&net.Dialer{Timeout: 10 * time.Second, Control: resolverControl}).DialContext
