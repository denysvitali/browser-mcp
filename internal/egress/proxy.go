// Package egress is an HTTP forward proxy that only reaches the public
// internet. It is meant to be the sole network path of an untrusted browser.
//
// Chromium bypasses its proxy for loopback and link-local destinations unless
// started with --proxy-bypass-list=<-loopback>, and WebRTC can send UDP around
// it unless --force-webrtc-ip-handling-policy=disable_non_proxied_udp is set.
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	connectTimeout        = 30 * time.Second // DNS plus every dial attempt
	dialTimeout           = 10 * time.Second // one address
	responseHeaderTimeout = 2 * time.Minute
	halfClosedIdleTimeout = 2 * time.Minute
)

type Options struct {
	Allow  []netip.Prefix // non-public ranges explicitly permitted
	Logger *slog.Logger   // defaults to discarding
}

// Proxy serves CONNECT and absolute-form http:// requests. The http.Server
// running it must not set ReadTimeout or WriteTimeout, which would cut off long
// transfers. Cancelling the server's BaseContext closes open tunnels.
type Proxy struct {
	allow   []netip.Prefix
	log     *slog.Logger
	forward *httputil.ReverseProxy

	mu       sync.Mutex
	failures map[string]string // latest message by host:port

	// Replaced in tests.
	lookup         func(ctx context.Context, host string) ([]netip.Addr, error)
	halfClosedIdle time.Duration
}

func New(opts Options) *Proxy {
	p := &Proxy{
		allow: opts.Allow,
		log:   opts.Logger,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		halfClosedIdle: halfClosedIdleTimeout,
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	p.forward = &httputil.ReverseProxy{
		// Using Rewrite rather than Director keeps X-Forwarded-For off.
		Rewrite: func(r *httputil.ProxyRequest) {
			// ReverseProxy drops query parameters it cannot parse.
			r.Out.URL.RawQuery = r.In.URL.RawQuery
		},
		Transport: &http.Transport{
			Proxy:                 nil, // never chain to an environment proxy
			DialContext:           p.dial,
			DisableCompression:    true, // pass bodies through untouched
			ResponseHeaderTimeout: responseHeaderTimeout,
			ExpectContinueTimeout: time.Second,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
		},
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.fail(w, r.URL.Host, err)
		},
	}
	return p
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect:
		p.connect(w, r)
	case r.URL.Scheme == "http" && r.URL.Host != "":
		p.forward.ServeHTTP(w, r)
	default:
		http.Error(w, "This is a forward proxy: send CONNECT or an absolute http:// URL.", http.StatusBadRequest)
	}
}

type blockedError struct {
	host, reason string
	addr         netip.Addr
}

func (e *blockedError) Error() string {
	return fmt.Sprintf("%s is blocked: %s is %s", e.host, e.addr, e.reason)
}

// maxFailures bounds the memory a page can use by requesting many hosts.
const maxFailures = 1000

// Failure returns what went wrong with the latest connection to host:port, or
// "". Browsers do not show the proxy's answer to a CONNECT.
func (p *Proxy) Failure(hostport string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failures[hostport]
}

func (p *Proxy) remember(hostport, msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failures == nil || len(p.failures) >= maxFailures {
		p.failures = map[string]string{}
	}
	p.failures[hostport] = msg
}

// fail reports err to the client. Internal addresses and resolver details go
// only to the log, since the reader is untrusted.
func (p *Proxy) fail(w http.ResponseWriter, host string, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if blocked, ok := errors.AsType[*blockedError](err); ok {
		p.log.Warn("egress blocked", "host", host, "addr", blocked.addr, "reason", blocked.reason)
		msg := fmt.Sprintf("Blocked by browser-mcp: %s points to %s. This browser can only reach the public internet.", host, blocked.reason)
		p.remember(host, msg)
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	p.log.Info("egress failed", "host", host, "err", err)
	msg := "Could not get a response from " + host + "."
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		msg = "Could not resolve " + host + "."
	}
	p.remember(host, msg)
	http.Error(w, msg, http.StatusBadGateway)
}

// dial resolves addr once and connects to one of the permitted results by IP,
// so a second DNS answer can never replace the one that was checked.
func (p *Proxy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	var candidates []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		candidates = []netip.Addr{ip}
	} else if candidates, err = p.lookup(ctx, host); err != nil {
		return nil, err
	}

	var blocked, failed error
	dialer := net.Dialer{Timeout: dialTimeout}
	for _, ip := range candidates {
		ip = ip.Unmap()
		if reason := blockReason(ip, p.allow); reason != "" {
			blocked = &blockedError{host: host, addr: ip, reason: reason}
			continue
		}
		conn, err := dialer.DialContext(ctx, network, netip.AddrPortFrom(ip, uint16(port)).String())
		if err == nil {
			return conn, nil
		}
		failed = errors.Join(failed, err)
	}
	switch {
	case failed != nil:
		return nil, failed
	case blocked != nil:
		return nil, blocked
	}
	return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	if host, port, err := net.SplitHostPort(r.URL.Host); err != nil || host == "" || port == "" {
		http.Error(w, "CONNECT needs a host:port target.", http.StatusBadRequest)
		return
	}
	upstream, err := p.dial(r.Context(), "tcp", r.URL.Host)
	if err != nil {
		p.fail(w, r.URL.Host, err)
		return
	}
	defer upstream.Close()

	client, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		p.log.Error("egress hijack failed", "err", err)
		http.Error(w, "CONNECT is not supported on this connection.", http.StatusInternalServerError)
		return
	}
	defer client.Close()
	stop := context.AfterFunc(r.Context(), func() {
		client.Close()
		upstream.Close()
	})
	defer stop()

	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// Bytes sent right behind the CONNECT are already in the server's buffer.
	early, _ := buf.Reader.Peek(buf.Reader.Buffered())
	if _, err := upstream.Write(early); err != nil {
		return
	}
	tunnel(client, upstream, p.halfClosedIdle)
}

// tunnel copies both ways until both sides finish or either fails. Once one
// side has finished, the other may only idle for so long: a browser that closed
// its socket looks the same as one that half-closed it, and a server that
// ignores the FIN would otherwise pin the tunnel forever.
func tunnel(a, b net.Conn, idle time.Duration) {
	var halfClosed atomic.Bool
	pipe := func(dst, src net.Conn) {
		if err := copyConn(dst, src, &halfClosed, idle); err != nil {
			a.Close()
			b.Close()
			return
		}
		halfClosed.Store(true)
		// Wake the opposite direction if it is already blocked.
		deadline := time.Now().Add(idle)
		dst.SetReadDeadline(deadline)
		src.SetWriteDeadline(deadline)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { pipe(a, b) })
	pipe(b, a)
	wg.Wait()
}

func copyConn(dst, src net.Conn, halfClosed *atomic.Bool, idle time.Duration) error {
	buf := make([]byte, 32<<10)
	for {
		if halfClosed.Load() {
			deadline := time.Now().Add(idle)
			src.SetReadDeadline(deadline)
			dst.SetWriteDeadline(deadline)
		}
		n, err := src.Read(buf)
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
