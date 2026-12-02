package codeximage

import (
	"context"
	"net"
	"net/netip"
	"strings"
)

func resolvePublicIP(ctx context.Context, host string) (netip.Addr, bool) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap(), isPublicIP(ip)
	}
	host = strings.TrimSuffix(host, ".")
	if !validDNSName(host) {
		return netip.Addr{}, false
	}
	// Use an absolute name to avoid search suffixes. Fail on a temporary
	// error even if only one address family failed, and reject mixed answers.
	resolver := &net.Resolver{PreferGo: true, StrictErrors: true}
	ips, err := resolver.LookupNetIP(ctx, "ip", host+".")
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, false
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return netip.Addr{}, false
		}
	}
	return ips[0].Unmap(), true
}

func validDNSName(host string) bool {
	dot := strings.LastIndexByte(host, '.')
	if len(host) > 253 || dot < 0 || dot == len(host)-1 {
		return false
	}
	tld := host[dot+1:]
	// Block local and special-use names before resolution. A letter at the
	// start of the TLD also rejects non-canonical numeric IPv4 spellings.
	if !isASCIILetter(tld[0]) {
		return false
	}
	switch strings.ToLower(tld) {
	case "alt", "arpa", "example", "internal", "invalid", "local", "localhost", "onion", "test":
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !isASCIILetter(c) && !(c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func isASCIILetter(c byte) bool {
	c |= 0x20 // fold ASCII case
	return c >= 'a' && c <= 'z'
}

var ipv6GlobalUnicast = netip.MustParsePrefix("2000::/3")

// IsGlobalUnicast alone admits special-use destinations such as shared IPv4
// space, documentation ranges, and IPv6 transition mechanisms.
var blockedPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),         // this network
	netip.MustParsePrefix("100.64.0.0/10"),     // shared address space
	netip.MustParsePrefix("168.63.129.16/32"),  // Azure platform virtual IP
	netip.MustParsePrefix("192.0.0.0/24"),      // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),      // documentation
	netip.MustParsePrefix("192.31.196.0/24"),   // AS112
	netip.MustParsePrefix("192.52.193.0/24"),   // AMT
	netip.MustParsePrefix("192.88.99.0/24"),    // deprecated 6to4 relay
	netip.MustParsePrefix("192.175.48.0/24"),   // AS112
	netip.MustParsePrefix("198.18.0.0/15"),     // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"),   // documentation
	netip.MustParsePrefix("203.0.113.0/24"),    // documentation
	netip.MustParsePrefix("240.0.0.0/4"),       // reserved
	netip.MustParsePrefix("2001::/23"),         // IETF protocol assignments, including Teredo
	netip.MustParsePrefix("2001:db8::/32"),     // documentation
	netip.MustParsePrefix("2002::/16"),         // 6to4
	netip.MustParsePrefix("2620:4f:8000::/48"), // AS112
	netip.MustParsePrefix("3ffe::/16"),         // former 6bone
	netip.MustParsePrefix("3fff::/20"),         // documentation
}

func isPublicIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !ipv6GlobalUnicast.Contains(ip)) {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
