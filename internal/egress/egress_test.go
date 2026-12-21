package egress

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestPolicy(t *testing.T) {
	var p Policy
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "192.168.1.1", "172.16.0.1", "100.64.0.1", "::1", "fd00::1", "fe80::1", "::ffff:127.0.0.1", "0.0.0.0"} {
		if err := p.Check(netip.MustParseAddr(a)); !errors.Is(err, ErrDenied) {
			t.Errorf("%s allowed by default: %v", a, err)
		}
	}
	for _, a := range []string{"140.82.112.3", "2606:4700::1111", "8.8.8.8"} {
		if err := p.Check(netip.MustParseAddr(a)); err != nil {
			t.Errorf("%s refused: %v", a, err)
		}
	}
	allow, err := ParsePrefixes("10.0.0.0/8, 127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	deny, _ := ParsePrefixes("10.9.0.0/16,8.8.8.8")
	p = Policy{Allow: allow, Deny: deny}
	for a, ok := range map[string]bool{"10.1.2.3": true, "127.0.0.1": true, "127.0.0.2": false, "10.9.1.1": false, "8.8.8.8": false, "8.8.4.4": true} {
		if err := p.Check(netip.MustParseAddr(a)); (err == nil) != ok {
			t.Errorf("%s: %v, want allowed=%v", a, err, ok)
		}
	}
	if _, err := ParsePrefixes("nope"); err == nil {
		t.Error("parsed nonsense")
	}
}

// proxied returns a client that goes through p.
func proxied(p *Proxy, tlsCfg *tls.Config) *http.Client {
	u, _ := url.Parse(p.URL)
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: tlsCfg}}
}

func TestProxy(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "tls ok") }))
	defer tlsSrv.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("the proxy's credential reached the server")
		}
		_, _ = io.WriteString(w, "plain ok")
	}))
	defer plain.Close()
	_, tlsPort, _ := net.SplitHostPort(strings.TrimPrefix(tlsSrv.URL, "https://"))
	_, plainPort, _ := net.SplitHostPort(strings.TrimPrefix(plain.URL, "http://"))
	port := func(s string) int { n, _ := strconv.Atoi(s); return n }
	loop, _ := ParsePrefixes("127.0.0.1")

	get := func(p *Proxy, u string) (string, int, error) {
		resp, err := proxied(p, tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig).Get(u)
		if err != nil {
			return "", 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b), resp.StatusCode, nil
	}

	// The loopback isn't allowed by default: refused, and recorded.
	p, err := Start(Dialer{Policy: Policy{Ports: []int{port(tlsPort)}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := get(p, tlsSrv.URL); err == nil {
		t.Fatal("CONNECT to the loopback went through")
	}
	if d := p.Denied(); len(d) != 1 || !strings.Contains(d[0], "127.0.0.1") {
		t.Fatalf("denied = %v", d)
	}
	// A name that resolves inside is refused too.
	if _, _, err := get(p, "https://localhost:"+tlsPort); err == nil {
		t.Fatal("CONNECT to localhost went through")
	}
	_ = p.Close()

	// Allowed: CONNECT works; plain http only with AllowHTTP and an allowed port.
	p, err = Start(Dialer{Policy: Policy{Allow: loop, Ports: []int{port(tlsPort)}}})
	if err != nil {
		t.Fatal(err)
	}
	if body, code, err := get(p, tlsSrv.URL); err != nil || code != 200 || body != "tls ok" {
		t.Fatalf("https through the proxy: %q %d %v", body, code, err)
	}
	if _, code, err := get(p, plain.URL); err != nil || code != http.StatusForbidden {
		t.Fatalf("plain http without AllowHTTP: %d %v", code, err)
	}
	_ = p.Close()
	p, err = Start(Dialer{Policy: Policy{Allow: loop, AllowHTTP: true, Ports: []int{port(plainPort)}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if body, code, err := get(p, plain.URL); err != nil || code != 200 || body != "plain ok" {
		t.Fatalf("plain http: %q %d %v", body, code, err)
	}
	// A CONNECT to a port not allowed is refused.
	if _, _, err := get(p, tlsSrv.URL); err == nil {
		t.Fatal("CONNECT to an unlisted port went through")
	}

	// Without the proxy's credential: 407.
	u, _ := url.Parse(p.URL)
	c, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "CONNECT 127.0.0.1:"+tlsPort+" HTTP/1.1\r\nHost: 127.0.0.1:"+tlsPort+"\r\nProxy-Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("gitdb:wrong"))+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("a wrong credential: %v %v", resp, err)
	}
}
