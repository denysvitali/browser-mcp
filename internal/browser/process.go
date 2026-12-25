package browser

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

// process is one running Chromium.
type process struct {
	conn   *cdpconn.Conn
	cmd    *exec.Cmd
	xvfb   *display
	exited chan struct{}
	stderr tail
}

func startProcess(ctx context.Context, opt Options) (*process, error) {
	profile := filepath.Join(opt.DataDir, "profile")
	// A profile left by a crashed browser holds nothing worth keeping.
	if err := os.RemoveAll(profile); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return nil, err
	}
	args := []string{
		"--remote-debugging-pipe",
		"--user-data-dir=" + profile,
		"--no-startup-window",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-sync",
		"--disable-breakpad",
		"--disable-dev-shm-usage", // Docker's default /dev/shm is 64MB
		"--mute-audio",
		"--password-store=basic",
		fmt.Sprintf("--window-size=%d,%d", opt.Width, opt.Height),
	}
	if opt.Proxy != "" {
		args = append(args,
			"--proxy-server=http://"+opt.Proxy,
			"--proxy-bypass-list=<-loopback>", // Chromium otherwise skips the proxy for localhost and link-local
			// UDP would go around the proxy.
			"--disable-quic",
			"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		)
	}
	if opt.WebGL {
		args = append(args, "--enable-unsafe-swiftshader") // "unsafe": compiles shaders from the page in the GPU process
	}
	if opt.NoSandbox {
		args = append(args, "--no-sandbox")
	}

	disableCoreDumps()
	theirIn, ourOut, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	ourIn, theirOut, err := os.Pipe()
	if err != nil {
		theirIn.Close()
		ourOut.Close()
		return nil, err
	}
	xd, displayName, err := startDisplay(opt.Xvfb, opt.Width, opt.Height)
	if err != nil {
		theirIn.Close()
		theirOut.Close()
		ourIn.Close()
		ourOut.Close()
		return nil, fmt.Errorf("starting virtual display (set BROWSER_MCP_XVFB if Xvfb is not on PATH): %w", err)
	}
	p := &process{xvfb: xd, exited: make(chan struct{})}
	p.cmd = exec.Command(opt.Chromium, args...)
	p.cmd.ExtraFiles = []*os.File{theirIn, theirOut} // fds 3 and 4
	p.cmd.Env = withDisplay(os.Environ(), displayName)
	p.cmd.Stderr = &p.stderr
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd.WaitDelay = 2 * time.Second
	err = p.cmd.Start()
	theirIn.Close()
	theirOut.Close()
	if err != nil {
		ourIn.Close()
		ourOut.Close()
		xd.stop()
		return nil, fmt.Errorf("starting chromium: %w", err)
	}
	p.conn = cdpconn.New(ourIn, ourOut)
	go func() {
		p.cmd.Wait()
		close(p.exited)
		p.conn.Close()
	}()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := cdp.Call(ctx, p.conn.Root(), browser.GetVersion, cdp.Empty{}); err != nil {
		p.kill()
		<-p.exited
		out := p.output()
		if strings.Contains(strings.ToLower(out), "sandbox") {
			out += "\nChromium's sandbox needs unprivileged user namespaces: run the container with the provided seccomp profile, or accept the risk and set BROWSER_MCP_NO_SANDBOX=true"
		}
		return nil, fmt.Errorf("chromium failed to start: %w\n%s", err, out)
	}
	return p, nil
}

// disableCoreDumps applies to this process and so to its children. Chromium only
// notices a crashed renderer once its dump is written, which can take minutes
// because of its huge address space. Linux ignores a limit of 0 when dumps are
// piped to a program, but 1 always means none.
func disableCoreDumps() {
	var l syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_CORE, &l) == nil && l.Max >= 1 {
		l.Cur = 1
		syscall.Setrlimit(syscall.RLIMIT_CORE, &l)
	}
}

// kill stops the whole process group.
func (p *process) kill() {
	select {
	case <-p.exited:
	default:
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	}
	p.conn.Close()
	p.xvfb.stop()
}

// withDisplay sets DISPLAY and drops WAYLAND_DISPLAY, so Chromium uses our
// Xvfb even if the server itself runs on a desktop.
func withDisplay(env []string, display string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "DISPLAY=") && !strings.HasPrefix(kv, "WAYLAND_DISPLAY=") {
			out = append(out, kv)
		}
	}
	return append(out, "DISPLAY="+display)
}

func (p *process) output() string { return p.stderr.String() }

// tail keeps the last few KB written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if n := len(t.buf) - 4096; n > 0 {
		t.buf = append([]byte(nil), t.buf[n:]...)
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}
