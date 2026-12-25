package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

var proxies = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("fd00::/8"),
}

func request(peer string, header http.Header) *http.Request {
	r := httptest.NewRequest("POST", "http://browser.test/mcp", nil)
	r.RemoteAddr = peer
	if header != nil {
		r.Header = header
	}
	return r
}

func TestOwner(t *testing.T) {
	t.Parallel()
	xff := func(v ...string) http.Header { return http.Header{"X-Forwarded-For": v} }
	user := func(v ...string) http.Header { return http.Header{"X-Forwarded-User": v} }
	tests := []struct {
		name, header, peer string
		headers            http.Header
		want               string // empty means rejected
	}{
		{"direct", "", "192.0.2.1:5", nil, "ip:192.0.2.1"},
		{"direct IPv6", "", "[2001:db8::1]:5", nil, "ip:2001:db8::1"},
		{"mapped peer", "", "[::ffff:192.0.2.1]:5", nil, "ip:192.0.2.1"},
		{"zone", "", "[fe80::1%eth0]:5", nil, "ip:fe80::1"},
		{"spoofed by untrusted peer", "", "192.0.2.1:5", xff("198.51.100.7"), "ip:192.0.2.1"},
		{"junk from untrusted peer", "", "192.0.2.1:5", xff("junk"), "ip:192.0.2.1"},
		{"one proxy", "", "10.0.0.1:5", xff("192.0.2.1"), "ip:192.0.2.1"},
		{"mapped proxy", "", "[::ffff:10.0.0.1]:5", xff("192.0.2.1"), "ip:192.0.2.1"},
		{"IPv6 proxy", "", "[fd00::1]:5", xff("2001:DB8:0::1"), "ip:2001:db8::1"},
		{"spoofed through proxy", "", "10.0.0.1:5", xff("198.51.100.7, 192.0.2.1"), "ip:192.0.2.1"},
		{"spoofed proxy address", "", "10.0.0.1:5", xff("198.51.100.7, 10.9.9.9, 192.0.2.1"), "ip:192.0.2.1"},
		{"junk left of the client", "", "10.0.0.1:5", xff("junk, 192.0.2.1"), "ip:192.0.2.1"},
		{"proxy chain", "", "10.0.0.1:5", xff("192.0.2.1, 10.0.0.3, ::ffff:10.0.0.2"), "ip:192.0.2.1"},
		{"several lines", "", "10.0.0.1:5", xff("198.51.100.7", "192.0.2.1", "10.0.0.2"), "ip:192.0.2.1"},
		{"only proxies", "", "10.0.0.1:5", xff("10.0.0.3, 10.0.0.2"), "ip:10.0.0.3"},
		{"proxy itself", "", "10.0.0.1:5", nil, "ip:10.0.0.1"},
		{"malformed", "", "10.0.0.1:5", xff("192.0.2.1, junk"), ""},
		{"malformed behind proxy", "", "10.0.0.1:5", xff("192.0.2.1, unknown, 10.0.0.2"), ""},
		{"empty entry", "", "10.0.0.1:5", xff("192.0.2.1,"), ""},
		{"empty header", "", "10.0.0.1:5", xff(""), ""},
		{"bad peer", "", "@", nil, ""},

		{"user", "X-Forwarded-User", "10.0.0.1:5", user("alice"), "user:alice"},
		{"user named like an owner", "X-Forwarded-User", "10.0.0.1:5", user("ip:192.0.2.1"), "user:ip:192.0.2.1"},
		{"user missing", "X-Forwarded-User", "10.0.0.1:5", xff("192.0.2.1"), ""},
		{"user empty", "X-Forwarded-User", "10.0.0.1:5", user(" "), ""},
		{"user twice", "X-Forwarded-User", "10.0.0.1:5", user("alice", "bob"), ""},
		{"user from untrusted peer", "X-Forwarded-User", "192.0.2.1:5", user("alice"), ""},
	}
	for _, tt := range tests {
		c := Clients{TrustedProxies: proxies, Header: tt.header}
		r := request(tt.peer, tt.headers)
		peer, err := peerAddr(r)
		var got string
		if err == nil {
			got, err = c.owner(r, peer)
		}
		if got != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("%s: got %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

func TestBaseURL(t *testing.T) {
	t.Parallel()
	forwarded := http.Header{"X-Forwarded-Proto": {"https"}, "X-Forwarded-Host": {"public.test"}}
	public, _ := url.Parse("https://configured.test/browser")
	for _, tt := range []struct {
		public  *url.URL
		trusted bool
		headers http.Header
		want    string
	}{
		{nil, false, nil, "http://browser.test"},
		{nil, false, forwarded, "http://browser.test"},
		{nil, true, forwarded, "https://public.test"},
		{nil, true, http.Header{"X-Forwarded-Proto": {"javascript"}}, "http://browser.test"},
		{public, true, forwarded, "https://configured.test/browser"},
	} {
		s := &server{opt: Options{PublicURL: tt.public}}
		if got := s.baseURL(request("10.0.0.1:5", tt.headers), tt.trusted).String(); got != tt.want {
			t.Errorf("got %s, want %s", got, tt.want)
		}
	}
}

// The listener is on loopback, as when a tunnel or same-pod proxy connects.
func TestHostAndOriginChecks(t *testing.T) {
	t.Parallel()
	public, _ := url.Parse("https://public.test")
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	for _, tt := range []struct {
		name, path, host, origin string
		opt                      Options
		rejected                 bool
	}{
		{name: "loopback host", path: "/mcp", host: "localhost:8080"},
		{name: "rebinding", path: "/mcp", host: "evil.test", rejected: true},
		{name: "rebinding downloads", path: "/downloads/a/b/c", host: "evil.test", rejected: true},
		{name: "public URL", path: "/mcp", host: "public.test", opt: Options{PublicURL: public}},
		{name: "trusted proxy", path: "/mcp", host: "public.test", opt: Options{Clients: Clients{TrustedProxies: loopback}}},
		{name: "cross origin", path: "/mcp", host: "localhost", origin: "https://evil.test", rejected: true},
		{name: "health without identity", path: "/healthz", host: "any.test", opt: Options{Clients: Clients{Header: "X-User"}}},
		{name: "no identity", path: "/mcp", host: "localhost", opt: Options{Clients: Clients{Header: "X-User"}}, rejected: true},
	} {
		srv := httptest.NewServer(New(tt.opt))
		method := "POST"
		if tt.path != "/mcp" {
			method = "GET"
		}
		req, _ := http.NewRequest(method, srv.URL+tt.path, nil)
		req.Host = tt.host
		if tt.origin != "" {
			req.Header.Set("Origin", tt.origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.StatusCode == http.StatusForbidden; got != tt.rejected {
			t.Errorf("%s: status %d", tt.name, resp.StatusCode)
		}
		srv.Close()
	}
}
