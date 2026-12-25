// Command browser-mcp lets AI agents drive Chromium over MCP. It is configured
// through BROWSER_MCP_* environment variables, see config.go.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/denysvitali/browser-mcp/internal/browser"
	"github.com/denysvitali/browser-mcp/internal/egress"
	"github.com/denysvitali/browser-mcp/internal/mcpserver"
	"github.com/denysvitali/browser-mcp/internal/web"
)

const shutdownTimeout = 5 * time.Second

func main() {
	cfg, err := loadConfig(os.LookupEnv)
	switch {
	case err != nil:
	case len(os.Args) == 1:
		err = run(cfg)
	case len(os.Args) == 2 && os.Args[1] == "healthcheck":
		err = healthcheck(cfg.Listen)
	default:
		err = errors.New("usage: browser-mcp [healthcheck]")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cfg config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	failed := make(chan error, 3) // one slot per server
	// Lives until the browser is gone, unlike ctx.
	serving, stopServing := context.WithCancel(context.Background())
	defer stopServing()
	serve := func(name, addr string, h http.Handler) (*http.Server, net.Addr, error) {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		// No read or write timeouts: tunnels, event streams and downloads are long.
		srv := &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
			BaseContext:       func(net.Listener) context.Context { return serving },
		}
		go func() {
			if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("%s: %w", name, err)
			}
		}()
		log.Info("listening", "server", name, "addr", l.Addr())
		return srv, l.Addr(), nil
	}

	filter := egress.New(egress.Options{Allow: cfg.AllowNetworks, Logger: log})
	proxy, proxyAddr, err := serve("egress", "127.0.0.1:0", filter)
	if err != nil {
		return err
	}
	defer proxy.Close()

	manager, err := browser.Start(ctx, browser.Options{
		Chromium:         cfg.Chromium,
		Xvfb:             cfg.Xvfb,
		NoSandbox:        cfg.NoSandbox,
		WebGL:            cfg.WebGL,
		Proxy:            proxyAddr.String(),
		ProxyFailure:     filter.Failure,
		DataDir:          cfg.DataDir,
		ProfilesDir:      cfg.ProfilesDir,
		Width:            cfg.Width,
		Height:           cfg.Height,
		MaxPerOwner:      cfg.MaxPerClient,
		MaxTotal:         cfg.MaxSessions,
		IdleTimeout:      cfg.IdleTimeout,
		MaxDownloadBytes: int64(cfg.MaxDownloadMB) << 20,
		Logger:           log,
	})
	if err != nil {
		return err
	}
	defer manager.Close()

	mcpServer, _, err := serve("mcp", cfg.Listen, mcpserver.New(mcpserver.Options{
		Manager:   manager,
		Clients:   mcpserver.Clients{TrustedProxies: cfg.TrustedProxies, Header: cfg.ClientIDHeader},
		PublicURL: cfg.PublicURL,
		Evaluate:  cfg.Evaluate,
		Profiles:  cfg.ProfilesDir != "",
		Logger:    log,
	}))
	if err != nil {
		return err
	}
	public := []*http.Server{mcpServer}
	if cfg.UIListen != "" {
		ui, _, err := serve("ui", cfg.UIListen, web.Handler(manager, log))
		if err != nil {
			return err
		}
		public = append(public, ui)
	}

	var failure error
	select {
	case <-ctx.Done():
	case failure = <-failed:
	}
	stop() // a second signal kills the process
	log.Info("shutting down")
	drain, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	stopped := make(chan struct{})
	for _, srv := range public {
		go func() {
			srv.Shutdown(drain)
			srv.Close()
			stopped <- struct{}{}
		}()
	}
	manager.Close() // ends running actions and live views, so requests finish
	for range public {
		<-stopped
	}
	return failure
}

// healthcheck asks the server on this machine whether it is up.
func healthcheck(listen string) error {
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, listen) // a wildcard address dials the local host
		},
	}}
	resp, err := client.Get("http://localhost/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}
