// Package netpolicy enforces one outbound destination policy for
// operator-supplied upstream URLs.
//
// Configuration validation decides whether a URL is well formed; this package
// decides whether the destination is permitted. Two checks apply:
//
//   - CheckBaseURL refuses a destination that is already known to be internal
//     (a loopback, private, link-local, shared, reserved or multicast literal,
//     or a name reserved for the local host) so a bad configuration fails at
//     startup instead of on the first request.
//   - Apply installs a dialer that resolves the host itself and refuses the
//     destination unless every resolved address is permitted. Because the
//     connection is made to an address this package checked, a name that
//     resolves to an internal address after configuration — DNS rebinding —
//     cannot reach it either.
//
// The zero Policy permits only globally routable unicast addresses. AllowPrivate
// exists for local development and tests, never for untrusted configuration.
//
// Refusals carry a reason class and never echo the host, address or URL, so
// they are safe to log, to return in a diagnostic and to map to a client
// response. This package does not follow redirects, choose a proxy or verify
// TLS; it only decides which addresses may be dialled.
package netpolicy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// Reason classifies a refusal without naming the destination.
type Reason string

const (
	ReasonLoopback    Reason = "loopback"
	ReasonPrivate     Reason = "private"
	ReasonLinkLocal   Reason = "link_local"
	ReasonUnspecified Reason = "unspecified"
	ReasonMulticast   Reason = "multicast"
	ReasonReserved    Reason = "reserved"
	ReasonShared      Reason = "carrier_grade_nat"
	ReasonName        Reason = "name_not_permitted"
	ReasonMalformed   Reason = "malformed_destination"
)

// ErrBlocked matches every refusal through errors.Is.
var ErrBlocked = errors.New("upstream destination is not permitted")

// BlockedError reports one refusal. It deliberately omits the destination.
type BlockedError struct{ Reason Reason }

func (e *BlockedError) Error() string { return ErrBlocked.Error() + ": " + string(e.Reason) }

// Is lets errors.Is(err, ErrBlocked) match without exposing the destination.
func (e *BlockedError) Is(target error) bool { return target == ErrBlocked }

// Policy is an immutable destination policy. The zero value permits only
// globally routable unicast addresses.
type Policy struct {
	// AllowPrivate permits loopback, private, link-local, shared, reserved and
	// multicast destinations. It exists for local development and tests.
	AllowPrivate bool
	// LookupIP resolves a host name. A nil value uses the system resolver.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
}

var (
	reservedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
		netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
		netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
		netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
		netip.MustParsePrefix("240.0.0.0/4"),     // reserved, including broadcast
		netip.MustParsePrefix("100::/64"),        // discard-only
		netip.MustParsePrefix("2001::/32"),       // Teredo
		netip.MustParsePrefix("2001:db8::/32"),   // documentation
	}
	sharedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT, including 100.100.100.200
	}
	sixToFour = netip.MustParsePrefix("2002::/16")
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	localNAT  = netip.MustParsePrefix("64:ff9b:1::/48")
)

// CheckAddr reports whether one address may be dialled.
func (p Policy) CheckAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return &BlockedError{Reason: ReasonMalformed}
	}
	if p.AllowPrivate {
		return nil
	}
	if addr.Zone() != "" {
		return &BlockedError{Reason: ReasonReserved}
	}
	a := addr.Unmap()
	switch {
	case a.IsUnspecified():
		return &BlockedError{Reason: ReasonUnspecified}
	case a.IsLoopback():
		return &BlockedError{Reason: ReasonLoopback}
	case a.IsMulticast():
		// Link-local and interface-local multicast are multicast first.
		return &BlockedError{Reason: ReasonMulticast}
	case a.IsLinkLocalUnicast():
		return &BlockedError{Reason: ReasonLinkLocal}
	case a.IsPrivate():
		return &BlockedError{Reason: ReasonPrivate}
	}
	if a.Is6() {
		// A transition prefix carries an IPv4 destination inside it; that
		// embedded address decides, so 2002:0a00:0001:: cannot smuggle 10.0.0.1.
		for _, t := range []struct {
			prefix  netip.Prefix
			extract func(netip.Addr) (netip.Addr, bool)
		}{{sixToFour, embeddedSixToFour}, {nat64, embeddedLastFour}, {localNAT, embeddedLastFour}} {
			if t.prefix.Contains(a) {
				v4, ok := t.extract(a)
				if !ok {
					return &BlockedError{Reason: ReasonReserved}
				}
				return p.CheckAddr(v4)
			}
		}
	}
	for _, prefix := range sharedPrefixes {
		if prefix.Contains(a) {
			return &BlockedError{Reason: ReasonShared}
		}
	}
	for _, prefix := range reservedPrefixes {
		if prefix.Contains(a) {
			return &BlockedError{Reason: ReasonReserved}
		}
	}
	return nil
}

func embeddedSixToFour(a netip.Addr) (netip.Addr, bool) {
	b := a.As16()
	return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
}

func embeddedLastFour(a netip.Addr) (netip.Addr, bool) {
	b := a.As16()
	return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
}

// CheckHost reports whether a host may be dialled. A literal address is
// classified immediately; a name is refused only when it is reserved for the
// local host, because a name's addresses are known only at dial time.
func (p Policy) CheckHost(host string) error {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "" {
		return &BlockedError{Reason: ReasonMalformed}
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return p.CheckAddr(addr)
	}
	// A name must be a plain DNS name; anything else is malformed rather than
	// a destination this package can reason about.
	for _, r := range h {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' && r != '.' {
			return &BlockedError{Reason: ReasonMalformed}
		}
	}
	if strings.HasPrefix(h, ".") || strings.Contains(h, "..") {
		return &BlockedError{Reason: ReasonMalformed}
	}
	if !p.AllowPrivate && (h == "localhost" || strings.HasSuffix(h, ".localhost")) {
		return &BlockedError{Reason: ReasonName}
	}
	return nil
}

// CheckURL reports whether a parsed URL's host may be dialled.
func (p Policy) CheckURL(u *url.URL) error {
	if u == nil || u.Hostname() == "" {
		return &BlockedError{Reason: ReasonMalformed}
	}
	return p.CheckHost(u.Hostname())
}

// CheckBaseURL reports whether an operator-supplied base URL may be dialled.
// Syntax remains the caller's concern; this only judges the destination.
func (p Policy) CheckBaseURL(base string) error {
	u, err := url.Parse(base)
	if err != nil {
		return &BlockedError{Reason: ReasonMalformed}
	}
	return p.CheckURL(u)
}

// Apply installs the policy dialer on t and returns it. Every other field is
// preserved, so TLS verification, timeouts and the absence of a proxy stay
// exactly as the caller configured them.
func (p Policy) Apply(t *http.Transport, dialer *net.Dialer) *http.Transport {
	if t == nil {
		t = &http.Transport{}
	}
	t.DialContext = p.DialContext(dialer)
	return t
}

// DialContext returns a dialer that resolves the host, refuses the destination
// unless every resolved address is permitted, and then connects to a checked
// address. A refused destination is never dialled, not even partially.
func (p Policy) DialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, &BlockedError{Reason: ReasonMalformed}
		}
		if err := p.CheckHost(host); err != nil {
			return nil, err
		}
		addrs, err := p.resolve(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			if err := p.CheckAddr(addr); err != nil {
				return nil, err
			}
		}
		var last error
		for _, addr := range addrs {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
			if err == nil {
				return conn, nil
			}
			last = err
		}
		if last == nil {
			return nil, &BlockedError{Reason: ReasonMalformed}
		}
		return nil, last
	}
}

func (p Policy) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	lookup := p.LookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	addrs, err := lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, &BlockedError{Reason: ReasonMalformed}
	}
	return addrs, nil
}
