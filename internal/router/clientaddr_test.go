package router

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

// TestClientAddr: X-Forwarded-For is believed only from a trusted proxy, and only as far as
// the first hop that isn't one, right to left.
func TestClientAddr(t *testing.T) {
	r := &Router{cfg: Config{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}}
	for _, c := range []struct {
		name, peer, xff, want string
	}{
		{"no proxy", "198.51.100.7:4000", "", "198.51.100.7:4000"},
		{"an untrusted peer's header", "198.51.100.7:4000", "203.0.113.9", "198.51.100.7:4000"},
		{"a trusted proxy", "10.1.2.3:4000", "203.0.113.9", "203.0.113.9"},
		{"a spoofed hop before it", "10.1.2.3:4000", "1.2.3.4, 203.0.113.9", "203.0.113.9"},
		{"two trusted proxies", "10.1.2.3:4000", "203.0.113.9, 10.9.9.9", "203.0.113.9"},
		{"only trusted hops", "10.1.2.3:4000", "10.9.9.9", "10.1.2.3:4000"},
		{"a trusted proxy with no header", "10.1.2.3:4000", "", "10.1.2.3:4000"},
		{"garbage", "10.1.2.3:4000", "not-an-ip", "10.1.2.3:4000"},
		{"IPv6", "[::ffff:10.1.2.3]:4000", "2001:db8::1", "2001:db8::1"},
	} {
		req := httptest.NewRequest("GET", "/acme/api.git/info/refs", nil)
		req.RemoteAddr = c.peer
		if c.xff != "" {
			req.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := r.clientAddr(req); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := (&Router{}).clientAddr(httptest.NewRequest("GET", "/", nil)); got != "192.0.2.1:1234" {
		t.Errorf("no trusted proxies: %q", got)
	}
}
