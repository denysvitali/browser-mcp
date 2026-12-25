package egress

import (
	"net/netip"
	"slices"
)

type blockedRange struct {
	prefix netip.Prefix
	reason string
}

func blockRange(cidr, reason string) blockedRange {
	return blockedRange{netip.MustParsePrefix(cidr), reason}
}

var (
	blockedRanges = []blockedRange{
		blockRange("0.0.0.0/8", "an unspecified address"),
		blockRange("10.0.0.0/8", "a private network address"),
		blockRange("100.64.0.0/10", "a carrier-grade NAT address"),
		blockRange("127.0.0.0/8", "a loopback address"),
		blockRange("168.63.129.16/32", "a cloud metadata address"), // Azure's, in otherwise public space
		blockRange("169.254.0.0/16", "a link-local address"),
		blockRange("172.16.0.0/12", "a private network address"),
		blockRange("192.0.0.0/24", "a reserved address"),
		blockRange("192.0.2.0/24", "a documentation address"),
		blockRange("192.88.99.0/24", "a reserved address"),
		blockRange("192.168.0.0/16", "a private network address"),
		blockRange("198.18.0.0/15", "a benchmarking address"),
		blockRange("198.51.100.0/24", "a documentation address"),
		blockRange("203.0.113.0/24", "a documentation address"),
		blockRange("224.0.0.0/4", "a multicast address"),
		blockRange("240.0.0.0/4", "a reserved address"),

		blockRange("::/128", "an unspecified address"),
		blockRange("::1/128", "a loopback address"),
		blockRange("fc00::/7", "a private network address"),
		blockRange("fe80::/10", "a link-local address"),
		blockRange("ff00::/8", "a multicast address"),
		blockRange("2001::/23", "a reserved address"),
		blockRange("2001:db8::/32", "a documentation address"),
		blockRange("3fff::/20", "a documentation address"),
	}

	globalIPv6 = netip.MustParsePrefix("2000::/3")
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour  = netip.MustParsePrefix("2002::/16")
	teredo     = netip.MustParsePrefix("2001::/32")
)

// blockReason describes why addr may not be dialled, or returns "" if it may.
func blockReason(addr netip.Addr, allow []netip.Prefix) string {
	addr = addr.Unmap()
	if slices.ContainsFunc(allow, func(p netip.Prefix) bool { return p.Contains(addr) }) {
		return ""
	}
	if embedded := embeddedIPv4(addr); embedded != nil {
		for _, v4 := range embedded {
			if reason := blockReason(v4, allow); reason != "" {
				return reason
			}
		}
		return ""
	}
	// Prefix.Contains never matches a zoned address.
	bare := addr.WithZone("")
	for _, r := range blockedRanges {
		if r.prefix.Contains(bare) {
			return r.reason
		}
	}
	// Anything else outside 2000::/3 is unallocated or special-purpose. That
	// includes local-use NAT64 (64:ff9b:1::/48): its operator picks where the
	// IPv4 address sits, so the embedded address cannot be checked reliably.
	if !addr.Is4() && (addr.Zone() != "" || !globalIPv6.Contains(addr)) {
		return "not a public internet address"
	}
	return ""
}

// embeddedIPv4 returns the IPv4 addresses a transition mechanism would route
// addr to, or nil if addr does not belong to one.
func embeddedIPv4(addr netip.Addr) []netip.Addr {
	b := addr.As16()
	switch {
	case nat64.Contains(addr):
		return []netip.Addr{netip.AddrFrom4([4]byte(b[12:16]))}
	case sixToFour.Contains(addr):
		return []netip.Addr{netip.AddrFrom4([4]byte(b[2:6]))}
	case teredo.Contains(addr):
		// The server, then the client, which is stored inverted.
		return []netip.Addr{
			netip.AddrFrom4([4]byte(b[4:8])),
			netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]}),
		}
	}
	return nil
}
