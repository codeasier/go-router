package netpolicy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func reasonOf(t *testing.T, err error) Reason {
	t.Helper()
	if err == nil {
		t.Fatal("destination was permitted")
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("refusal does not match ErrBlocked: %v", err)
	}
	var blocked *BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("refusal is not a BlockedError: %v", err)
	}
	return blocked.Reason
}

// refusal dials through dial and returns the refusal reason. A permitted
// destination closes the connection and fails the test.
func refusal(t *testing.T, dial func(context.Context, string, string) (net.Conn, error), address string) Reason {
	t.Helper()
	conn, err := dial(context.Background(), "tcp", address)
	if conn != nil {
		conn.Close()
	}
	return reasonOf(t, err)
}

func TestCheckAddrClassification(t *testing.T) {
	for _, tc := range []struct {
		addr   string
		reason Reason // empty means permitted
	}{
		{"93.184.216.34", ""},
		{"8.8.8.8", ""},
		{"2606:2800:220:1:248:1893:25c8:1946", ""},
		{"127.0.0.1", ReasonLoopback},
		{"127.5.6.7", ReasonLoopback},
		{"::1", ReasonLoopback},
		{"::ffff:127.0.0.1", ReasonLoopback},
		{"10.0.0.1", ReasonPrivate},
		{"172.16.0.1", ReasonPrivate},
		{"192.168.1.1", ReasonPrivate},
		{"fd00::1", ReasonPrivate},
		{"169.254.169.254", ReasonLinkLocal},
		{"fe80::1", ReasonLinkLocal},
		{"100.100.100.200", ReasonShared},
		{"0.0.0.0", ReasonUnspecified},
		{"::", ReasonUnspecified},
		{"224.0.0.1", ReasonMulticast},
		{"ff02::1", ReasonMulticast},
		{"192.0.2.1", ReasonReserved},
		{"198.18.0.1", ReasonReserved},
		{"203.0.113.9", ReasonReserved},
		{"240.0.0.1", ReasonReserved},
		{"255.255.255.255", ReasonReserved},
		{"2001:db8::1", ReasonReserved},
		{"2001::1", ReasonReserved},
		{"100::1", ReasonReserved},
		{"2002:0a00:0001::1", ReasonPrivate},
		{"2002:7f00:0001::1", ReasonLoopback},
		{"2002:0808:0808::1", ""},
		{"64:ff9b::0a00:0001", ReasonPrivate},
		{"64:ff9b::7f00:0001", ReasonLoopback},
		{"64:ff9b::5db8:d822", ""},
		{"fe80::1%eth0", ReasonReserved},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			addr, err := netip.ParseAddr(tc.addr)
			if err != nil {
				t.Fatal(err)
			}
			err = (Policy{}).CheckAddr(addr)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("public address refused: %v", err)
				}
				return
			}
			if got := reasonOf(t, err); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
			if strings.Contains(err.Error(), tc.addr) {
				t.Fatalf("refusal echoed the destination: %q", err.Error())
			}
			if (Policy{AllowPrivate: true}).CheckAddr(addr) != nil {
				t.Fatal("explicit opt-in still refused the address")
			}
		})
	}
	if reasonOf(t, (Policy{}).CheckAddr(netip.Addr{})) != ReasonMalformed {
		t.Fatal("invalid address must be malformed")
	}
}

func TestCheckHostAndBaseURL(t *testing.T) {
	for _, tc := range []struct {
		host   string
		reason Reason
	}{
		{"example.com", ""},
		{"api.x.ai", ""},
		{"provider.invalid", ""},
		{"localhost", ReasonName},
		{"LOCALHOST.", ReasonName},
		{"peer.localhost", ReasonName},
		{"127.0.0.1", ReasonLoopback},
		{"[::1]", ReasonMalformed},
		{"", ReasonMalformed},
	} {
		t.Run("host="+tc.host, func(t *testing.T) {
			err := (Policy{}).CheckHost(tc.host)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("public host refused: %v", err)
				}
				return
			}
			if got := reasonOf(t, err); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
	for _, tc := range []struct {
		base   string
		reason Reason
	}{
		{"https://api.x.ai/v1", ""},
		{"https://169.254.169.254/latest/meta-data", ReasonLinkLocal},
		{"https://100.100.100.200/latest/meta-data", ReasonShared},
		{"https://10.1.2.3:8443/v1", ReasonPrivate},
		{"https://[::1]:8443/v1", ReasonLoopback},
		{"https://localhost:8443/v1", ReasonName},
		{"https:///v1", ReasonMalformed},
		{"://nonsense", ReasonMalformed},
	} {
		t.Run("base="+tc.base, func(t *testing.T) {
			err := (Policy{}).CheckBaseURL(tc.base)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("public base URL refused: %v", err)
				}
				return
			}
			if got := reasonOf(t, err); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
	if reasonOf(t, (Policy{}).CheckURL(nil)) != ReasonMalformed {
		t.Fatal("nil URL must be malformed")
	}
	if (Policy{AllowPrivate: true}).CheckBaseURL("https://127.0.0.1:8443/v1") != nil {
		t.Fatal("explicit opt-in must permit a loopback base URL")
	}
}

// waitAccepted polls until the listener has seen want connections, so an
// accepted connection is not missed because the goroutine has not run yet.
func waitAccepted(t *testing.T, accepted *atomic.Int32, want int32) {
	t.Helper()
	for range 200 {
		if accepted.Load() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("connections = %d, want %d", accepted.Load(), want)
}

// countingListener accepts and immediately closes connections so a test can
// prove whether a destination was dialled at all.
func countingListener(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conn.Close()
		}
	}()
	return ln.Addr().String(), &accepted
}

func TestDialRefusesInternalDestinationWithoutConnecting(t *testing.T) {
	addr, accepted := countingListener(t)

	_, err := (Policy{}).DialContext(nil)(context.Background(), "tcp", addr)
	if got := reasonOf(t, err); got != ReasonLoopback {
		t.Fatalf("reason = %q, want loopback", got)
	}
	if accepted.Load() != 0 {
		t.Fatal("a refused destination was connected")
	}

	conn, err := (Policy{AllowPrivate: true}).DialContext(nil)(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("opt-in dial failed: %v", err)
	}
	conn.Close()
	waitAccepted(t, accepted, 1)
}

func TestDialRefusesRebindingAndPartiallyInternalAnswers(t *testing.T) {
	addr, accepted := countingListener(t)
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	loopback := netip.MustParseAddr("127.0.0.1")
	public := netip.MustParseAddr("93.184.216.34")

	// A name that resolves to an internal address after configuration is
	// refused at dial time, and nothing is connected.
	rebound := Policy{LookupIP: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{loopback}, nil
	}}
	if got := refusal(t, rebound.DialContext(nil), net.JoinHostPort("rebind.example", port)); got != ReasonLoopback {
		t.Fatalf("reason = %q, want loopback", got)
	}
	if accepted.Load() != 0 {
		t.Fatal("a rebound internal destination was connected")
	}

	// One internal answer refuses the whole destination: no partial dial.
	mixed := Policy{LookupIP: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{public, loopback}, nil
	}}
	if got := refusal(t, mixed.DialContext(nil), net.JoinHostPort("mixed.example", port)); got != ReasonLoopback {
		t.Fatalf("reason = %q, want loopback", got)
	}
	if accepted.Load() != 0 {
		t.Fatal("a partially internal destination was connected")
	}

	// A permitted answer is dialled at the address this package checked.
	pinned := Policy{AllowPrivate: true, LookupIP: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{loopback}, nil
	}}
	conn, err := pinned.DialContext(nil)(context.Background(), "tcp", net.JoinHostPort("pinned.example", port))
	if err != nil {
		t.Fatalf("permitted name dial failed: %v", err)
	}
	conn.Close()
	waitAccepted(t, accepted, 1)

	if got := refusal(t, (Policy{}).DialContext(nil), "no-port"); got != ReasonMalformed {
		t.Fatalf("reason = %q, want malformed", got)
	}
	empty := Policy{LookupIP: func(context.Context, string) ([]netip.Addr, error) { return nil, nil }}
	if got := refusal(t, empty.DialContext(nil), net.JoinHostPort("empty.example", port)); got != ReasonMalformed {
		t.Fatalf("reason = %q, want malformed", got)
	}
}

func TestApplyKeepsTransportConfigurationAndEnforcesPolicy(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer peer.Close()

	tr := (Policy{}).Apply(&http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10}, &net.Dialer{})
	if !tr.DisableKeepAlives || tr.MaxResponseHeaderBytes != 32<<10 || tr.Proxy != nil || tr.TLSClientConfig != nil {
		t.Fatal("Apply changed unrelated transport configuration")
	}
	req, err := http.NewRequest("GET", peer.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); reasonOf(t, err) != ReasonLoopback {
		t.Fatalf("transport did not enforce the policy: %v", err)
	}

	allowed := (Policy{AllowPrivate: true}).Apply(&http.Transport{}, nil)
	res, err := allowed.RoundTrip(req)
	if err != nil {
		t.Fatalf("permitted transport failed: %v", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || string(body) != "ok" || res.StatusCode != 200 {
		t.Fatalf("unexpected permitted response: %v %q", err, body)
	}
	if (Policy{}).Apply(nil, nil).DialContext == nil {
		t.Fatal("Apply must install a dialer even on a fresh transport")
	}
}
