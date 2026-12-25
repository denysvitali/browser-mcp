package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// Clients decides who a request comes from. Forwarding headers are only
// believed when the direct peer is a trusted proxy.
type Clients struct {
	TrustedProxies []netip.Prefix
	// Header names the header in which a trusted proxy passes an authenticated
	// user. The proxy must overwrite any copy sent by the client. When empty,
	// clients are told apart by IP address.
	Header string
}

// client is the caller of the current request. It travels as a context value,
// which unlike an internal header cannot be supplied from outside.
type client struct {
	owner   string
	baseURL *url.URL // where this server is reachable for the client
}

type clientKey struct{}

func clientFrom(ctx context.Context) client {
	c, ok := ctx.Value(clientKey{}).(client)
	if !ok {
		panic("mcpserver: request bypassed the identify middleware")
	}
	return c
}

func (s *server) identify(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := peerAddr(r)
		if err == nil {
			var c client
			trusted := s.opt.Clients.trusts(peer)
			if c.owner, err = s.opt.Clients.owner(r, peer); err == nil {
				if err = s.checkHost(r, trusted); err == nil {
					c.baseURL = s.baseURL(r, trusted)
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, c)))
					return
				}
			}
		}
		s.log.Warn("request rejected", "peer", r.RemoteAddr, "err", err)
		http.Error(w, "Forbidden: "+err.Error(), http.StatusForbidden)
	})
}

func peerAddr(r *http.Request) (netip.Addr, error) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, errors.New("cannot determine the peer address")
	}
	return normalize(ap.Addr()), nil
}

func normalize(a netip.Addr) netip.Addr { return a.Unmap().WithZone("") }

func (c Clients) trusts(a netip.Addr) bool {
	return slices.ContainsFunc(c.TrustedProxies, func(p netip.Prefix) bool { return p.Contains(a) })
}

// owner returns "user:<name>" or "ip:<address>"; the prefixes keep a user
// named like an address from matching that address.
func (c Clients) owner(r *http.Request, peer netip.Addr) (string, error) {
	if c.Header != "" {
		if !c.trusts(peer) {
			return "", errors.New("requests must come through a trusted proxy")
		}
		v := r.Header.Values(c.Header)
		if len(v) != 1 || strings.TrimSpace(v[0]) == "" {
			return "", fmt.Errorf("the proxy must send exactly one non-empty %s header", c.Header)
		}
		return "user:" + strings.TrimSpace(v[0]), nil
	}
	ip, err := c.clientIP(r, peer)
	if err != nil {
		return "", err
	}
	return "ip:" + ip.String(), nil
}

// clientIP walks X-Forwarded-For from the nearest hop to the first address
// that is not a trusted proxy. Anything further left was supplied by that
// client and is never looked at.
func (c Clients) clientIP(r *http.Request, peer netip.Addr) (netip.Addr, error) {
	ip := peer
	forwarded := r.Header.Values("X-Forwarded-For")
	if len(forwarded) == 0 {
		return ip, nil
	}
	for _, hop := range slices.Backward(strings.Split(strings.Join(forwarded, ","), ",")) {
		if !c.trusts(ip) {
			break
		}
		a, err := netip.ParseAddr(strings.TrimSpace(hop))
		if err != nil {
			return ip, errors.New("malformed X-Forwarded-For header")
		}
		ip = normalize(a)
	}
	return ip, nil
}

// checkHost stops DNS rebinding: a website that points its own name at
// 127.0.0.1 to reach a local server through the user's browser. It replaces the
// SDK's check, which would also reject a reverse proxy on the same host or pod.
// Such a proxy passes by being trusted, or by using the configured public host.
func (s *server) checkHost(r *http.Request, trusted bool) error {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || trusted || !isLoopback(local.String()) || isLoopback(r.Host) {
		return nil
	}
	if s.opt.PublicURL != nil && strings.EqualFold(r.Host, s.opt.PublicURL.Host) {
		return nil
	}
	return fmt.Errorf("unexpected Host %q on a loopback connection; if this is a reverse proxy, trust its address or set the public URL", r.Host)
}

func isLoopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func (s *server) baseURL(r *http.Request, trusted bool) *url.URL {
	if s.opt.PublicURL != nil {
		return s.opt.PublicURL
	}
	u := &url.URL{Scheme: "http", Host: r.Host}
	if r.TLS != nil {
		u.Scheme = "https"
	}
	if trusted {
		if proto := firstValue(r, "X-Forwarded-Proto"); proto == "http" || proto == "https" {
			u.Scheme = proto
		}
		if host := firstValue(r, "X-Forwarded-Host"); host != "" {
			u.Host = host
		}
	}
	return u
}

func firstValue(r *http.Request, header string) string {
	v, _, _ := strings.Cut(r.Header.Get(header), ",")
	return strings.TrimSpace(v)
}
