// Package egress is how a node reaches outside hosts for mirrors (M6.X1) without being a
// way into the network it sits in (SSRF). git never dials out itself: it goes through a
// Proxy on the loopback, which resolves each host, checks every address against the Policy
// and dials only an address that passed, so neither a name pointing inside nor DNS
// rebinding between check and dial gets through.
package egress

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Policy says which addresses may be dialed.
type Policy struct {
	// Allow admits addresses even in the ranges denied by default (an internal git server,
	// tests on the loopback); Deny refuses addresses that would pass. Deny wins.
	Allow, Deny []netip.Prefix
	// AllowHTTP admits plain http:// (port 80 unless allowed otherwise); by default only
	// https:// through CONNECT on port 443 is.
	AllowHTTP bool
	// Ports are the ports CONNECT may reach besides 443 (and 80 with AllowHTTP).
	Ports []int
}

// ErrDenied is a dial the policy refused.
var ErrDenied = errors.New("egress: address not allowed")

// ParsePrefixes parses a comma-separated list of CIDR prefixes or addresses.
func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for f := range strings.SplitSeq(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if !strings.Contains(f, "/") {
			a, err := netip.ParseAddr(f)
			if err != nil {
				return nil, fmt.Errorf("egress: %q: %w", f, err)
			}
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("egress: %q: %w", f, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// internal are the ranges refused unless Allow names them: everything that isn't the public
// internet, including the cloud metadata services.
var internal = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001:db8::/32", "fc00::/7", "fe80::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// Check says whether a may be dialed.
func (p Policy) Check(a netip.Addr) error {
	a = a.Unmap()
	for _, d := range p.Deny {
		if d.Contains(a) {
			return fmt.Errorf("%w: %s is denied", ErrDenied, a)
		}
	}
	for _, al := range p.Allow {
		if al.Contains(a) {
			return nil
		}
	}
	for _, in := range internal {
		if in.Contains(a) {
			return fmt.Errorf("%w: %s is not a public address", ErrDenied, a)
		}
	}
	return nil
}

func (p Policy) portOK(port int, connect bool) bool {
	if port == 443 || (port == 80 && p.AllowHTTP && !connect) {
		return true
	}
	for _, q := range p.Ports {
		if q == port {
			return true
		}
	}
	return false
}

// Dialer dials host:port by the policy: it resolves host and dials the first address that
// passes, refusing when none does.
type Dialer struct {
	Policy   Policy
	Resolver *net.Resolver
	Timeout  time.Duration
	Quota    *Quota // nil: no bound on what is received
}

// DialContext dials addr ("host:port") over tcp.
func (d Dialer) DialContext(ctx context.Context, addr string) (net.Conn, error) {
	host, ps, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(ps)
	if err != nil {
		return nil, fmt.Errorf("egress: bad port in %q", addr)
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		r := d.Resolver
		if r == nil {
			r = net.DefaultResolver
		}
		if addrs, err = r.LookupNetIP(ctx, "ip", host); err != nil {
			return nil, fmt.Errorf("egress: resolving %s: %w", host, err)
		}
	}
	var refused error
	nd := net.Dialer{Timeout: d.Timeout}
	if nd.Timeout == 0 {
		nd.Timeout = 30 * time.Second
	}
	for _, a := range addrs {
		if err := d.Policy.Check(a); err != nil {
			refused = err
			continue
		}
		c, err := nd.DialContext(ctx, "tcp", netip.AddrPortFrom(a.Unmap(), uint16(port)).String()) // #nosec G115 -- port parsed above
		if err == nil {
			if d.Quota != nil {
				c = &quotaConn{Conn: c, q: d.Quota}
			}
			return c, nil
		}
		refused = err
	}
	if refused == nil {
		refused = fmt.Errorf("egress: %s has no addresses", host)
	}
	return nil, fmt.Errorf("egress: %s: %w", host, refused)
}

// Quota bounds the bytes received over a Dialer's connections, in all: a remote could
// otherwise fill the node's disk before anyone looks at what it sent.
type Quota struct {
	Max int64
	n   atomic.Int64
}

// ErrQuota ends a read past the Quota.
var ErrQuota = errors.New("egress: the remote sent too much")

// Exceeded says whether a read was refused.
func (q *Quota) Exceeded() bool { return q.n.Load() > q.Max }

type quotaConn struct {
	net.Conn
	q *Quota
}

func (c *quotaConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.q.n.Add(int64(n)) > c.q.Max {
		return 0, ErrQuota
	}
	return n, err
}

// Proxy is an HTTP proxy on the loopback for one caller: git's http.proxy. It takes CONNECT
// (https) and, with AllowHTTP, plain requests; every connection goes through Dialer, and a
// random credential keeps other local processes out.
type Proxy struct {
	// URL is the proxy's URL, credential included, for git's http.proxy.
	URL string

	d     Dialer
	ln    net.Listener
	srv   *http.Server
	auth  string
	wg    sync.WaitGroup
	mu    sync.Mutex
	conns map[net.Conn]bool
	// denied are the dials the policy refused, for the caller's error message.
	denied []string
}

// Start starts a Proxy; Close stops it and every connection through it.
func Start(d Dialer) (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		_ = ln.Close()
		return nil, err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	p := &Proxy{d: d, ln: ln, conns: map[net.Conn]bool{},
		auth: "Basic " + base64.StdEncoding.EncodeToString([]byte("gitdb:"+tok)),
		URL:  "http://gitdb:" + tok + "@" + ln.Addr().String()}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	p.wg.Add(1)
	go func() { defer p.wg.Done(); _ = p.srv.Serve(ln) }()
	return p, nil
}

// Close stops the proxy.
func (p *Proxy) Close() error {
	err := p.srv.Close()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
	return err
}

// Denied lists the dials the policy refused, as messages.
func (p *Proxy) Denied() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.denied...)
}

func (p *Proxy) refuse(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrDenied) {
		p.mu.Lock()
		p.denied = append(p.denied, err.Error())
		p.mu.Unlock()
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Proxy-Authorization") != p.auth {
		w.Header().Set("Proxy-Authenticate", `Basic realm="gitdb"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	if !p.d.Policy.AllowHTTP || r.URL.Scheme != "http" {
		p.refuse(w, fmt.Errorf("%w: plain http to %s", ErrDenied, r.URL.Host))
		return
	}
	port := 80
	if ps := r.URL.Port(); ps != "" {
		port, _ = strconv.Atoi(ps)
	}
	if !p.d.Policy.portOK(port, false) {
		p.refuse(w, fmt.Errorf("%w: port %d", ErrDenied, port))
		return
	}
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return p.d.DialContext(ctx, addr) }}
	defer tr.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
	resp, err := tr.RoundTrip(out)
	if err != nil {
		p.refuse(w, unwrapDial(err))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// unwrapDial digs a policy refusal out of a transport error.
func unwrapDial(err error) error {
	if errors.Is(err, ErrDenied) {
		var oe *net.OpError
		if errors.As(err, &oe) && oe.Err != nil {
			return oe.Err
		}
	}
	return err
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	_, ps, err := net.SplitHostPort(r.Host)
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil || !p.d.Policy.portOK(port, true) {
		p.refuse(w, fmt.Errorf("%w: CONNECT to %s", ErrDenied, r.Host))
		return
	}
	up, err := p.d.DialContext(r.Context(), r.Host)
	if err != nil {
		p.refuse(w, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		http.Error(w, "no hijacking", http.StatusInternalServerError)
		return
	}
	down, buf, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	if _, err := down.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		_, _ = up.Close(), down.Close()
		return
	}
	p.mu.Lock()
	p.conns[up], p.conns[down] = true, true
	p.mu.Unlock()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		done := make(chan struct{}, 2)
		go func() {
			if buf.Reader.Buffered() > 0 {
				_, _ = io.CopyN(up, buf, int64(buf.Reader.Buffered()))
			}
			_, _ = io.Copy(up, down)
			done <- struct{}{}
		}()
		go func() { _, _ = io.Copy(down, up); done <- struct{}{} }()
		<-done
		_, _ = up.Close(), down.Close()
		<-done
		p.mu.Lock()
		delete(p.conns, up)
		delete(p.conns, down)
		p.mu.Unlock()
	}()
}
