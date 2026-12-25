// Package browser runs one Chromium process and hands out isolated sessions.
// Each session is its own browser context (cookies, storage, downloads) with
// one active tab plus any popups the site opened.
package browser

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
)

var (
	ErrNotFound = errors.New("no such session: it was closed, expired, lost in a browser crash, or belongs to someone else; use session_list or session_create")
	ErrLimit    = errors.New("session limit reached: close a session first")
)

// Options configures a Manager. Zero limits and durations mean "no limit".
type Options struct {
	Chromium         string // path to the executable
	Xvfb             string // virtual display binary; defaults to "Xvfb"
	NoSandbox        bool
	WebGL            bool                         // in software; there is no GPU
	Proxy            string                       // host:port of the egress proxy; empty means direct
	ProxyFailure     func(hostport string) string // why the proxy refused a host, or ""
	DataDir          string                       // holds Chromium's files and downloads; wiped on start
	ProfilesDir      string                       // keeps saved profiles, see profile.go; empty disables them
	Width, Height    int
	MaxPerOwner      int
	MaxTotal         int
	IdleTimeout      time.Duration
	MaxDownloadBytes int64 // per file
	Logger           *slog.Logger
}

// Manager owns the browser process and all sessions.
type Manager struct {
	opt Options
	log *slog.Logger

	launch sync.Mutex // serialises (re)launching

	mu       sync.Mutex
	proc     *process
	display  *display // shared by successive Chromium processes
	sessions map[string]*Session
	reserved map[string]int    // sessions being created, per owner
	inUse    map[string]string // session id by path of its profile
	closed   bool
	stop     chan struct{}
}

// Start launches Chromium, so a broken setup fails immediately. If Chromium
// later crashes, its sessions are lost and the next Create relaunches it.
func Start(ctx context.Context, opt Options) (*Manager, error) {
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	if opt.Width == 0 || opt.Height == 0 {
		opt.Width, opt.Height = 1280, 800
	}
	if opt.Xvfb == "" {
		opt.Xvfb = "Xvfb"
	}
	dir, err := filepath.Abs(opt.DataDir)
	if err != nil {
		return nil, err
	}
	// Only our own subdirectory is wiped, whatever DataDir points at.
	opt.DataDir = filepath.Join(dir, "browser-mcp")
	if opt.ProfilesDir != "" {
		if opt.ProfilesDir, err = filepath.Abs(opt.ProfilesDir); err != nil {
			return nil, err
		}
		if strings.HasPrefix(opt.ProfilesDir+"/", opt.DataDir+"/") {
			return nil, fmt.Errorf("profiles cannot be kept in %s, which is wiped on start", opt.DataDir)
		}
		// Find out now that it is not writable, not when the first login is lost.
		probe := filepath.Join(opt.ProfilesDir, ".writable")
		if err := errors.Join(writeFile(probe, nil), os.Remove(probe)); err != nil {
			return nil, fmt.Errorf("profiles cannot be saved: %w", err)
		}
	}
	if err := os.RemoveAll(opt.DataDir); err != nil {
		return nil, err
	}
	m := &Manager{opt: opt, log: opt.Logger, sessions: map[string]*Session{}, reserved: map[string]int{}, inUse: map[string]string{}, stop: make(chan struct{})}
	if _, err := m.process(ctx); err != nil {
		m.Close()
		return nil, err
	}
	go m.reapIdle()
	return m, nil
}

// process returns the running browser, launching it if needed.
func (m *Manager) process(ctx context.Context) (*process, error) {
	m.launch.Lock()
	defer m.launch.Unlock()
	m.mu.Lock()
	p, closed := m.proc, m.closed
	m.mu.Unlock()
	if closed {
		return nil, errors.New("shutting down")
	}
	if p != nil {
		return p, nil
	}
	d, err := m.ensureDisplay()
	if err != nil {
		return nil, fmt.Errorf("starting the virtual display (is BROWSER_MCP_XVFB right?): %w", err)
	}
	p, err = startProcess(ctx, m.opt, d)
	if err != nil {
		return nil, err
	}
	p.conn.Root().Listen(m.onRootEvent)
	on := true
	_, err = cdp.Call(ctx, p.conn.Root(), target.SetAutoAttach, target.SetAutoAttachParams{
		AutoAttach: true, WaitForDebuggerOnStart: true, Flatten: &on,
		Filter: target.Filter{{Type: "page"}},
	})
	if err != nil {
		p.kill()
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		p.kill()
		return nil, errors.New("shutting down")
	}
	m.proc = p
	m.mu.Unlock()
	go func() {
		<-p.conn.Done()
		p.kill()
		m.mu.Lock()
		m.proc = nil
		var lost []*Session
		for id, s := range m.sessions {
			if s.proc == p {
				lost = append(lost, s)
				delete(m.sessions, id)
			}
		}
		closed := m.closed
		m.mu.Unlock()
		if !closed {
			m.log.Error("chromium exited", "lost_sessions", len(lost), "output", p.output())
		}
		for _, s := range lost {
			s.dispose()
		}
	}()
	return p, nil
}

// ensureDisplay returns the running display, starting one if needed. m.launch
// must be held.
func (m *Manager) ensureDisplay() (*display, error) {
	m.mu.Lock()
	d := m.display
	m.mu.Unlock()
	if d != nil && d.running() {
		return d, nil
	}
	if err := os.MkdirAll(m.opt.DataDir, 0o700); err != nil {
		return nil, err
	}
	d, err := startDisplay(m.opt.Xvfb, filepath.Join(m.opt.DataDir, "Xauthority"), m.opt.Width, m.opt.Height)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		d.stop()
		return nil, errors.New("shutting down")
	}
	m.display = d
	return d, nil
}

func (m *Manager) onRootEvent(method string, params jsonv2.Value) {
	if method != target.AttachedToTarget.Method {
		return
	}
	var ev target.EventAttachedToTarget
	// initDownloads' browser sessions are announced here too.
	if jsonv2.Unmarshal(params, &ev) != nil || ev.TargetInfo.Type != "page" {
		return
	}
	m.mu.Lock()
	var owner *Session
	for _, s := range m.sessions {
		if s.contextID == ev.TargetInfo.BrowserContextID {
			owner = s
		}
	}
	p := m.proc
	m.mu.Unlock()
	if p == nil {
		return
	}
	if owner == nil {
		m.log.Warn("ignoring page outside any session", "url", ev.TargetInfo.URL)
		return
	}
	go owner.attachTab(p.conn.Session(ev.SessionID), ev.TargetInfo)
}

// Create opens a new isolated session with one blank tab. If profile is not
// empty, the session continues with the cookies saved under that name.
func (m *Manager) Create(ctx context.Context, owner, name, profile string) (*Session, error) {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	m.mu.Lock()
	mine, total := m.reserved[owner], len(m.sessions)
	for _, n := range m.reserved {
		total += n
	}
	for _, s := range m.sessions {
		if s.Owner == owner {
			mine++
		}
	}
	if (m.opt.MaxPerOwner > 0 && mine >= m.opt.MaxPerOwner) || (m.opt.MaxTotal > 0 && total >= m.opt.MaxTotal) {
		m.mu.Unlock()
		return nil, ErrLimit
	}
	id, profilePath := strings.ToLower(rand.Text()[:12]), ""
	if profile != "" {
		var err error
		if profilePath, err = m.claimProfile(owner, profile, id); err != nil {
			m.mu.Unlock()
			return nil, err
		}
	}
	m.reserved[owner]++
	m.mu.Unlock()
	registered := false // from then on, the session releases its profile
	reserved := true
	release := func() { // with m.mu held
		if reserved {
			reserved = false
			if m.reserved[owner]--; m.reserved[owner] == 0 {
				delete(m.reserved, owner)
			}
		}
	}
	defer func() {
		m.mu.Lock()
		release()
		m.mu.Unlock()
		if !registered {
			m.releaseProfile(profilePath)
		}
	}()

	p, err := m.process(ctx)
	if err != nil {
		return nil, err
	}
	root := p.conn.Root()
	bc, err := cdp.Call(ctx, root, target.CreateBrowserContext, target.CreateBrowserContextParams{})
	if err != nil {
		return nil, err
	}
	s := &Session{
		ID:        id,
		Owner:     owner,
		Name:      name,
		Profile:   profile,
		CreatedAt: time.Now(),
		mgr:       m,
		proc:      p,
		contextID: bc.BrowserContextID,
		lastUsed:  time.Now(),
		act:       make(chan struct{}, 1),
		done:      make(chan struct{}),
		frames:    map[cdp.FrameID]bool{},
		changed:   make(chan struct{}),
	}
	s.dir = filepath.Join(m.opt.DataDir, "downloads", s.ID)
	s.uploads = filepath.Join(m.opt.DataDir, "uploads", s.ID)
	s.profilePath = profilePath
	m.mu.Lock()
	release()
	if m.proc != p {
		m.mu.Unlock()
		return nil, errors.New("browser crashed while creating the session; try again")
	}
	m.sessions[s.ID] = s
	registered = true
	m.mu.Unlock()

	s.act <- struct{}{} // busy, so a slow start does not count as idle
	err = s.init(ctx)
	s.touch()
	<-s.act
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("creating session: %w", err)
	}
	m.log.Info("session created", "session", s.ID, "owner", owner)
	return s, nil
}

// Get returns the owner's session. Another owner's session is ErrNotFound.
func (m *Manager) Get(owner, id string) (*Session, error) {
	s, err := m.Lookup(id)
	if err != nil || s.Owner != owner {
		return nil, ErrNotFound
	}
	return s, nil
}

// Lookup finds a session regardless of owner; only the human UI may use it.
func (m *Manager) Lookup(id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[id]; s != nil {
		return s, nil
	}
	return nil, ErrNotFound
}

// List returns the owner's sessions, oldest first.
func (m *Manager) List(owner string) []*Session {
	return slices.DeleteFunc(m.All(), func(s *Session) bool { return s.Owner != owner })
}

// All returns every session, oldest first; only the human UI may use it.
func (m *Manager) All() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b *Session) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return all
}

func (m *Manager) reapIdle() {
	if m.opt.IdleTimeout <= 0 {
		return
	}
	t := time.NewTicker(max(m.opt.IdleTimeout/10, time.Second))
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			for _, s := range m.All() {
				if s.Idle() > m.opt.IdleTimeout {
					m.log.Info("session expired", "session", s.ID)
					s.Close()
				}
			}
		}
	}
}

// Close ends all sessions and the browser, and deletes their data.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	p, d := m.proc, m.display
	m.mu.Unlock()
	close(m.stop)
	for _, s := range m.All() {
		s.Close()
	}
	if p != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cdp.Call(ctx, p.conn.Root(), browser.Close, cdp.Empty{})
		cancel()
		p.kill()
	}
	if d != nil {
		d.stop()
	}
	os.RemoveAll(m.opt.DataDir)
}
