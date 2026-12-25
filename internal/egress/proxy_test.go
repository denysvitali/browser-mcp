package egress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}

func serve(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

// start serves p and returns its address and a client that uses it.
func start(t *testing.T, p *Proxy) (string, *http.Client) {
	t.Helper()
	s := serve(t, p)
	u, _ := url.Parse(s.URL)
	tr := &http.Transport{Proxy: http.ProxyURL(u)}
	t.Cleanup(tr.CloseIdleConnections)
	return u.Host, &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func get(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// roundTrip sends raw bytes to addr and reads one response.
func roundTrip(t *testing.T, addr, raw string) (*net.TCPConn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	method, _, _ := strings.Cut(raw, " ")
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	return conn.(*net.TCPConn), br, resp
}

func TestForwardHTTP(t *testing.T) {
	var got *http.Request
	origin := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Connection", "X-Hop")
		w.Header().Set("X-Hop", "1")
		io.WriteString(w, "hello")
	}))
	addr, _ := start(t, New(Options{Allow: loopback}))
	host := strings.TrimPrefix(origin.URL, "http://")
	_, _, resp := roundTrip(t, addr, "GET "+origin.URL+"/a%2Fb?x=1;y=%zz HTTP/1.1\r\nHost: "+host+
		"\r\nProxy-Connection: keep-alive\r\nProxy-Authorization: secret\r\nConnection: X-Drop\r\nX-Drop: 1\r\nX-Keep: 1\r\n\r\n")
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(body) != "hello" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Hop") != "" || resp.Header.Get("Via") != "" {
		t.Errorf("response headers: %v", resp.Header)
	}
	if got.RequestURI != "/a%2Fb?x=1;y=%zz" || got.Host != host {
		t.Errorf("origin saw %q on host %q", got.RequestURI, got.Host)
	}
	if len(got.Header) != 1 || got.Header.Get("X-Keep") != "1" {
		t.Errorf("origin saw headers %v, want only X-Keep", got.Header)
	}
}

func TestStreamsResponse(t *testing.T) {
	release := make(chan struct{})
	origin := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	_, client := start(t, New(Options{Allow: loopback}))
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	close(release)
}

func TestBadRequests(t *testing.T) {
	addr, _ := start(t, New(Options{}))
	for _, target := range []string{"GET /", "OPTIONS /", "GET https://example.com/", "CONNECT example.com", "CONNECT /x"} {
		_, _, resp := roundTrip(t, addr, target+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", target, resp.StatusCode)
		}
	}
}

func TestBlockedByHostname(t *testing.T) {
	p := New(Options{})
	p.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("::ffff:169.254.169.254")}, nil
	}
	addr, client := start(t, p)
	status, body := get(t, client, "http://intranet.example/")
	if status != http.StatusForbidden || !strings.Contains(body, "intranet.example") || strings.Contains(body, "169.254") {
		t.Errorf("GET: got %d %q", status, body)
	}
	_, _, resp := roundTrip(t, addr, "CONNECT intranet.example:443 HTTP/1.1\r\nHost: intranet.example:443\r\n\r\n")
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("CONNECT: got %d, want 403", resp.StatusCode)
	}
}

func TestBadGateway(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close() // nothing listens here any more

	p := New(Options{Allow: loopback})
	p.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, Server: "10.0.0.53:53", IsNotFound: true}
	}
	_, client := start(t, p)
	for _, u := range []string{"http://missing.example/", "http://" + ln.Addr().String()} {
		if status, body := get(t, client, u); status != http.StatusBadGateway || strings.Contains(body, "10.0.0.53") {
			t.Errorf("%s: got %d %q", u, status, body)
		}
	}
}

// Only 127.0.0.1 has a listener, so success means the blocked address was
// skipped and the refused one was passed over, all from a single lookup.
func TestDialsRemainingAddresses(t *testing.T) {
	origin := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	var lookups atomic.Int32
	p := New(Options{Allow: loopback})
	p.lookup = func(context.Context, string) ([]netip.Addr, error) {
		lookups.Add(1)
		return []netip.Addr{
			netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.1"),
		}, nil
	}
	_, client := start(t, p)
	u, _ := url.Parse(origin.URL)
	if status, body := get(t, client, "http://multi.example:"+u.Port()); status != 200 || body != "ok" {
		t.Errorf("got %d %q", status, body)
	}
	if n := lookups.Load(); n != 1 {
		t.Errorf("resolved %d times, want 1", n)
	}
}

func TestRedirectToPrivateBlocked(t *testing.T) {
	origin := serve(t, http.RedirectHandler("http://169.254.169.254/latest/meta-data/", http.StatusFound))
	_, client := start(t, New(Options{Allow: loopback}))
	var hops int
	client.CheckRedirect = func(*http.Request, []*http.Request) error { hops++; return nil }
	status, body := get(t, client, origin.URL)
	if hops != 1 {
		t.Errorf("client saw %d redirects, want 1", hops)
	}
	if status != http.StatusForbidden || !strings.Contains(body, "link-local") {
		t.Errorf("got %d %q", status, body)
	}
}

func TestUpgradeOverPlainHTTP(t *testing.T) {
	origin := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		line, _ := buf.ReadString('\n')
		io.WriteString(conn, line)
	}))
	addr, _ := start(t, New(Options{Allow: loopback}))
	conn, br, resp := roundTrip(t, addr, "GET "+origin.URL+" HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("got %d, want 101", resp.StatusCode)
	}
	io.WriteString(conn, "ping\n")
	if line, err := br.ReadString('\n'); line != "ping\n" {
		t.Errorf("got %q, %v", line, err)
	}
}

// listen runs handle on the first connection.
func listen(t *testing.T, handle func(*net.TCPConn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		handle(conn.(*net.TCPConn))
	}()
	return ln.Addr().String()
}

func TestConnectHalfClose(t *testing.T) {
	// Replies only after the client's EOF, so it needs a working half-close.
	target := listen(t, func(c *net.TCPConn) {
		data, _ := io.ReadAll(c)
		c.Write(data)
	})
	addr, _ := start(t, New(Options{Allow: loopback}))
	conn, br, resp := roundTrip(t, addr, fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %[1]s\r\n\r\nearly ", target))
	if resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	late := strings.Repeat("late", 1<<18)
	go func() {
		io.WriteString(conn, late)
		conn.CloseWrite()
	}()
	got, err := io.ReadAll(br)
	if err != nil || string(got) != "early "+late {
		t.Errorf("echoed %d bytes, %v; want %d", len(got), err, len("early "+late))
	}
}

func TestTunnelReleasedWhenServerIgnoresClose(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	target := listen(t, func(*net.TCPConn) { <-release })
	p := New(Options{Allow: loopback})
	p.halfClosedIdle = 50 * time.Millisecond
	returned := make(chan struct{})
	s := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		p.ServeHTTP(w, r)
	}))
	conn, _, _ := roundTrip(t, s.Listener.Addr().String(), fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", target))
	conn.Close()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("tunnel still open after the client left")
	}
}
