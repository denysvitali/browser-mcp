package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const envPrefix = "BROWSER_MCP_"

type config struct {
	Listen         string
	UIListen       string // empty disables the UI
	Chromium       string
	Xvfb           string
	NoSandbox      bool
	WebGL          bool
	DataDir        string
	ProfilesDir    string // empty disables saved profiles
	TrustedProxies []netip.Prefix
	ClientIDHeader string
	PublicURL      *url.URL
	AllowNetworks  []netip.Prefix
	IdleTimeout    time.Duration
	MaxSessions    int
	MaxPerClient   int
	MaxDownloadMB  int
	Width, Height  int
	Evaluate       bool
	LogLevel       slog.Level
}

// loadConfig reads the environment and reports all problems at once. An empty
// variable counts as unset, except UI_LISTEN.
func loadConfig(lookup func(string) (string, bool)) (config, error) {
	var errs []error
	c := config{
		UIListen:       ":8081",
		Listen:         setting(lookup, &errs, "LISTEN", ":8080", parseListen),
		Chromium:       setting(lookup, &errs, "CHROMIUM", "/usr/bin/chromium", parseString),
		Xvfb:           setting(lookup, &errs, "XVFB", "Xvfb", parseString),
		NoSandbox:      setting(lookup, &errs, "NO_SANDBOX", "false", parseBool),
		WebGL:          setting(lookup, &errs, "ENABLE_WEBGL", "false", parseBool),
		DataDir:        setting(lookup, &errs, "DATA_DIR", os.TempDir(), parseString),
		ProfilesDir:    setting(lookup, &errs, "PROFILES_DIR", "", parseString),
		TrustedProxies: setting(lookup, &errs, "TRUSTED_PROXIES", "", parsePrefixes),
		ClientIDHeader: setting(lookup, &errs, "CLIENT_ID_HEADER", "", parseHeader),
		PublicURL:      setting(lookup, &errs, "PUBLIC_URL", "", parsePublicURL),
		AllowNetworks:  setting(lookup, &errs, "ALLOW_NETWORKS", "", parsePrefixes),
		IdleTimeout:    setting(lookup, &errs, "IDLE_TIMEOUT", "30m", parseDuration),
		MaxSessions:    setting(lookup, &errs, "MAX_SESSIONS", "20", parseCount),
		MaxPerClient:   setting(lookup, &errs, "MAX_SESSIONS_PER_CLIENT", "5", parseCount),
		MaxDownloadMB:  setting(lookup, &errs, "MAX_DOWNLOAD_MB", "1024", parseCount),
		Evaluate:       setting(lookup, &errs, "ENABLE_EVALUATE", "false", parseBool),
		LogLevel:       setting(lookup, &errs, "LOG_LEVEL", "info", parseLevel),
	}
	if v, ok := lookup(envPrefix + "UI_LISTEN"); ok {
		c.UIListen = v
		if v != "" {
			c.UIListen = setting(lookup, &errs, "UI_LISTEN", "", parseListen)
		}
	}
	size := setting(lookup, &errs, "VIEWPORT", "1280x800", parseViewport)
	c.Width, c.Height = size[0], size[1]
	if c.ClientIDHeader != "" && len(c.TrustedProxies) == 0 {
		errs = append(errs, errors.New(envPrefix+"CLIENT_ID_HEADER needs "+envPrefix+"TRUSTED_PROXIES: otherwise every request would be rejected"))
	}
	if c.ProfilesDir != "" && c.ClientIDHeader == "" {
		errs = append(errs, errors.New(envPrefix+"PROFILES_DIR needs "+envPrefix+"CLIENT_ID_HEADER: an IP address can pass to another client, who would get the saved logins"))
	}
	return c, errors.Join(errs...)
}

func setting[T any](lookup func(string) (string, bool), errs *[]error, name, fallback string, parse func(string) (T, error)) T {
	raw, _ := lookup(envPrefix + name)
	if raw = strings.TrimSpace(raw); raw == "" {
		raw = fallback
	}
	v, err := parse(raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s%s=%q: %w", envPrefix, name, raw, err))
	}
	return v
}

func parseString(s string) (string, error) { return s, nil }

func parseBool(s string) (bool, error) {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return false, errors.New("want true or false")
	}
	return v, nil
}

func parseListen(s string) (string, error) {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", errors.New("want an address such as :8080 or 127.0.0.1:8080")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", errors.New("want a port number from 0 to 65535")
	}
	return s, nil
}

// parsePrefixes accepts comma-separated CIDRs and addresses. IPv4-mapped IPv6
// ones become IPv4, because addresses are unmapped before they are compared.
func parsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		p, err := netip.ParsePrefix(item)
		if err != nil {
			a, aerr := netip.ParseAddr(item)
			if aerr != nil || a.Zone() != "" {
				return nil, fmt.Errorf("%q is not a CIDR or IP address", item)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Addr().Is4In6() {
			if p.Bits() < 96 {
				return nil, fmt.Errorf("%q covers more than the IPv4-mapped range", item)
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func parseHeader(s string) (string, error) {
	if strings.ContainsFunc(s, func(r rune) bool {
		return r != '-' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	}) {
		return "", errors.New("want a header name such as X-Forwarded-User")
	}
	return s, nil
}

func parsePublicURL(s string) (*url.URL, error) {
	if s == "" {
		return nil, nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("want an http(s) URL such as https://browser.example.com, without credentials or query")
	}
	return u, nil
}

// parseDuration and parseCount accept 0 as "no limit".
func parseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, errors.New("want a duration such as 30m, or 0 for no limit")
	}
	return d, nil
}

func parseCount(s string) (int, error) {
	n, err := strconv.ParseUint(s, 10, 31)
	if err != nil {
		return 0, errors.New("want a whole number, or 0 for no limit")
	}
	return int(n), nil
}

func parseViewport(s string) ([2]int, error) {
	w, h, _ := strings.Cut(s, "x")
	width, err1 := strconv.Atoi(w)
	height, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil || min(width, height) < 100 || max(width, height) > 8192 {
		return [2]int{}, errors.New("want WIDTHxHEIGHT such as 1280x800, each from 100 to 8192")
	}
	return [2]int{width, height}, nil
}

func parseLevel(s string) (l slog.Level, err error) {
	if l.UnmarshalText([]byte(s)) != nil {
		return l, errors.New("want debug, info, warn or error")
	}
	return l, nil
}
