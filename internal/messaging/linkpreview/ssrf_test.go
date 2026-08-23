package unfurl

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestIsBlockedIPRejectsInternalTargets pins the SSRF policy itself. Every entry
// here is an address that, if dialable, turns the unfurler into a probe of the
// host's own network -- the cloud metadata endpoint most obviously, but a private
// subnet or a link-local address is just as much of a leak.
func TestIsBlockedIPRejectsInternalTargets(t *testing.T) {
	blocked := []struct {
		name string
		ip   string
	}{
		{"ipv4 loopback", "127.0.0.1"},
		{"ipv4 loopback alias", "127.0.0.53"},
		{"ipv6 loopback", "::1"},
		{"cloud metadata", "169.254.169.254"},
		{"link-local", "169.254.1.1"},
		{"ipv6 link-local", "fe80::1"},
		{"private 10/8", "10.0.0.1"},
		{"private 172.16/12", "172.16.5.4"},
		{"private 192.168/16", "192.168.1.1"},
		{"multicast", "224.0.0.1"},
		{"unspecified", "0.0.0.0"},
		{"ipv6 unspecified", "::"},
		{"ipv6 unique-local fc00::/7", "fc00::1"},
		{"ipv6 unique-local fd00::/8", "fd12:3456:789a::1"},
	}

	for _, tt := range blocked {
		t.Run(tt.name, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			if ip == nil {
				t.Fatalf("test bug: %q is not an IP", tt.ip)
			}
			if !isBlockedIP(ip) {
				t.Fatalf("isBlockedIP(%s) = false; SSRF target is reachable", tt.ip)
			}
		})
	}

	if isBlockedIP(nil) != true {
		t.Fatal("isBlockedIP(nil) must be true; an unresolvable host is not a safe host")
	}

	for _, ok := range []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"} {
		if isBlockedIP(net.ParseIP(ok)) {
			t.Fatalf("isBlockedIP(%s) = true; public addresses must stay reachable", ok)
		}
	}
}

// TestProductionPolicyPortAllowList proves the dialer refuses odd ports. Without
// it the unfurler is a port scanner for anything the resolver will answer for.
func TestProductionPolicyPortAllowList(t *testing.T) {
	for _, port := range []string{"", "80", "443", "8080"} {
		if !productionPolicy.portAllowed(port) {
			t.Fatalf("port %q should be allowed", port)
		}
	}
	for _, port := range []string{"22", "25", "3306", "5432", "6379", "9200", "11211"} {
		if productionPolicy.portAllowed(port) {
			t.Fatalf("port %q must not be allowed", port)
		}
	}
}

// TestUnfurlRefusesLoopbackEndToEnd is the end-to-end proof: a real Service built
// by NewService cannot reach a server on 127.0.0.1, even when handed its exact
// URL. The handler records whether it was ever entered, so a pass cannot come
// from the request succeeding and the assertion being wrong.
func TestUnfurlRefusesLoopbackEndToEnd(t *testing.T) {
	var reached bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>secret</title></head></html>`))
	}))
	defer srv.Close()

	_, err := NewService(nil).Unfurl(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("Unfurl reached a loopback address")
	}
	if reached {
		t.Fatal("the request was actually served; the dialer did not block it")
	}
	if !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("expected an SSRF refusal, got %v", err)
	}
}

// TestUnfurlRefusesNonHTTPScheme covers the check that happens before any dial.
func TestUnfurlRefusesNonHTTPScheme(t *testing.T) {
	for _, raw := range []string{"file:///etc/passwd", "gopher://example.com/", "ftp://example.com/"} {
		if _, err := NewService(nil).Unfurl(context.Background(), raw); err == nil {
			t.Fatalf("Unfurl(%q) should have been refused", raw)
		}
	}
}

// newTestService builds a Service that may talk to loopback, so the rest of the
// suite can use httptest. It is the only place in the package that relaxes the
// dial policy, and it relaxes nothing else: the same transport, redirect cap and
// scheme checks still apply.
func newTestService() *Service {
	return newService(nil, dialPolicy{
		portAllowed: func(string) bool { return true },
		ipBlocked:   func(net.IP) bool { return false },
	})
}

// TestTestServiceStillEnforcesRedirectScheme guards the seam itself: relaxing the
// IP policy for tests must not accidentally relax anything else.
func TestTestServiceStillEnforcesRedirectScheme(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://example.com/", http.StatusFound)
	}))
	defer srv.Close()

	if _, err := newTestService().Unfurl(context.Background(), srv.URL); err == nil {
		t.Fatal("a redirect to a non-http(s) scheme should have been refused")
	}
}
