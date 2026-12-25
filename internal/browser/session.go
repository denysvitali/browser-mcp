package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

// actionTimeout bounds every action, so a stuck page cannot hang an agent.
const actionTimeout = 30 * time.Second

const maxLog = 200

var (
	ErrHumanControl = errors.New("a human is controlling this session from the web UI; try again later")
	ErrDialogOpen   = errors.New("a JavaScript dialog is blocking the page; use handle_dialog")
	ErrCrashed      = errors.New("the page crashed; load it again with history or navigate")
	ErrTimeout      = errors.New("timed out: the page is busy or frozen; try again, or reload it with history")
	errClosed       = errors.New("the session was closed")

	// errInterrupted ends an action because a dialog opened. The action did
	// happen, so callers see success and the dialog in State.
	errInterrupted = errors.New("a dialog opened")
)

// Session is one isolated browser context. Methods are safe for concurrent use.
type Session struct {
	ID        string
	Owner     string
	Name      string
	Profile   string // saved profile it uses, or ""
	Restored  int    // cookies that came from the profile
	CreatedAt time.Time

	mgr           *Manager
	proc          *process
	contextID     cdp.BrowserContextID
	dir           string // downloads
	uploads       string // files handed to pages
	profilePath   string
	profileLoaded atomic.Bool
	browser       *cdpconn.Session
	act           chan struct{} // held by the running Do
	done          chan struct{}
	closeOnce     sync.Once

	mu         sync.Mutex
	lastUsed   time.Time
	lastDo     time.Time // start of the latest action that may change the page
	tabs       []*Tab
	active     *Tab
	nextTab    int
	nextUpload int
	nextRef    int
	downloads  []*Download          // unfiltered, see ownDownloads
	frames     map[cdp.FrameID]bool // every frame the session ever had
	human      bool
	log        []LogEntry
	cast       screencast
	changed    chan struct{} // closed and replaced whenever observable state changes
}

// LogEntry is one agent action, shown in the UI.
type LogEntry struct {
	Time     time.Time     `json:"time"`
	Action   string        `json:"action"`
	Detail   string        `json:"detail,omitempty"`
	Error    string        `json:"error,omitempty"`
	Duration time.Duration `json:"duration"`
}

// State is a cheap summary, readable even while a dialog blocks the page.
type State struct {
	URL          string     `json:"url"`
	Title        string     `json:"title"`
	Status       int        `json:"status,omitempty"` // HTTP status of the page if it is an error
	Loading      bool       `json:"loading,omitempty"`
	Tabs         []TabInfo  `json:"tabs,omitempty"`
	Dialog       *Dialog    `json:"dialog,omitempty"`
	Downloads    []Download `json:"downloads,omitempty"`
	HumanControl bool       `json:"human_control,omitempty"`
}

// TabInfo describes one tab.
type TabInfo struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	Active bool   `json:"active"`
}

func (s *Session) init(ctx context.Context) error {
	if err := s.initDownloads(ctx); err != nil {
		return err
	}
	// Nobody can answer a permission prompt, so pages would wait forever.
	for _, name := range []string{"geolocation", "notifications", "camera", "microphone"} {
		_, err := cdp.Call(ctx, s.proc.conn.Root(), browser.SetPermission, browser.SetPermissionParams{
			Permission: &browser.PermissionDescriptor{Name: name}, Setting: browser.PermissionSettingDenied, BrowserContextID: s.contextID,
		})
		if err != nil {
			return err
		}
	}
	if err := s.loadProfile(ctx); err != nil {
		return err
	}
	return s.openTab(ctx)
}

// openTab creates a blank tab and waits until it is attached and active.
func (s *Session) openTab(ctx context.Context) error {
	on := true
	r, err := cdp.Call(ctx, s.proc.conn.Root(), target.CreateTarget, target.CreateTargetParams{
		URL: "about:blank", BrowserContextID: s.contextID, NewWindow: &on,
	})
	if err != nil {
		return err
	}
	return s.waitFor(ctx, func() bool {
		return slices.ContainsFunc(s.tabs, func(t *Tab) bool { return t.targetID == r.TargetID })
	})
}

// waitFor blocks until cond, evaluated with s.mu held, is true.
func (s *Session) waitFor(ctx context.Context, cond func() bool) error {
	for {
		s.mu.Lock()
		ok, ch := cond(), s.changed
		s.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-ch:
		case <-s.done:
			return errClosed
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// notify wakes waitFor callers. s.mu must be held.
func (s *Session) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Do runs one agent action that may change the page. Actions of a session run
// one at a time. detail goes to the UI's log, so it must not contain typed text.
func (s *Session) Do(ctx context.Context, action, detail string, fn func(context.Context, *Tab) error) error {
	return s.run(ctx, action, detail, true, fn)
}

// Observe runs a read-only action; it may run alongside others and during
// human control.
func (s *Session) Observe(ctx context.Context, action, detail string, fn func(context.Context, *Tab) error) error {
	return s.run(ctx, action, detail, false, fn)
}

func (s *Session) run(ctx context.Context, action, detail string, exclusive bool, fn func(context.Context, *Tab) error) (err error) {
	start := time.Now()
	defer func() { s.record(start, action, detail, err) }()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer context.AfterFunc(s.context(), func() { cancel(errClosed) })()

	if exclusive {
		select {
		case s.act <- struct{}{}:
			defer func() { <-s.act }()
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	s.mu.Lock()
	s.lastUsed = time.Now()
	human, tab := s.human, s.active
	if exclusive && !human {
		s.lastDo = start
	}
	s.mu.Unlock()
	if exclusive && human {
		return ErrHumanControl
	}
	if tab == nil { // the page closed its last tab
		if err := s.openTab(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		tab = s.active
		s.mu.Unlock()
		if tab == nil {
			return errClosed
		}
	}
	stop, err := tab.guard(action == "navigate" || action == "history", func(why error) { cancel(why) })
	if err != nil {
		return err
	}
	defer stop()
	err = fn(ctx, tab)
	switch {
	case err == nil:
	case context.Cause(ctx) == errInterrupted:
		return nil
	case context.Cause(ctx) == ErrCrashed:
		return ErrCrashed
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	}
	return err
}

// context is cancelled when the session closes.
func (s *Session) context() context.Context { return doneContext{context.Background(), s.done} }

type doneContext struct {
	context.Context
	done chan struct{}
}

func (c doneContext) Done() <-chan struct{} { return c.done }
func (c doneContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func (s *Session) record(start time.Time, action, detail string, err error) {
	e := LogEntry{Time: start, Action: action, Detail: detail, Duration: time.Since(start)}
	if err != nil {
		e.Error = err.Error()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, e)
	if n := len(s.log) - maxLog; n > 0 {
		s.log = slices.Delete(s.log, 0, n)
	}
	s.notify()
}

// Log returns recent actions, oldest first.
func (s *Session) Log() []LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

// State summarises the session.
func (s *Session) State(ctx context.Context) State {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.mu.Lock()
	tabs, active := slices.Clone(s.tabs), s.active
	st := State{HumanControl: s.human}
	s.mu.Unlock()
	st.Downloads = s.Downloads()
	for _, t := range tabs {
		info := t.info(ctx)
		info.Active = t == active
		if info.Active {
			st.URL, st.Title = info.URL, info.Title
			st.Dialog, st.Loading = t.status()
			t.mu.Lock()
			st.Status = t.httpStatus
			t.mu.Unlock()
		}
		st.Tabs = append(st.Tabs, info)
	}
	return st
}

// SwitchTab makes a tab the active one.
func (s *Session) SwitchTab(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tabs {
		if t.ID == id {
			s.active = t
			s.lastUsed = time.Now()
			s.notify()
			return nil
		}
	}
	return fmt.Errorf("no tab %q", id)
}

// CloseTab closes a tab; the most recent remaining one becomes active.
func (s *Session) CloseTab(ctx context.Context, id string) error {
	s.mu.Lock()
	i := slices.IndexFunc(s.tabs, func(t *Tab) bool { return t.ID == id })
	if i < 0 {
		s.mu.Unlock()
		return fmt.Errorf("no tab %q", id)
	}
	t := s.tabs[i]
	s.lastUsed = time.Now()
	s.mu.Unlock()
	if _, err := cdp.Call(ctx, s.proc.conn.Root(), target.CloseTarget, target.CloseTargetParams{TargetID: t.targetID}); err != nil {
		return err
	}
	return s.waitFor(ctx, func() bool { return !slices.Contains(s.tabs, t) })
}

// TakeControl pauses the agent's actions until release is called.
func (s *Session) TakeControl() (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.human {
		return nil, errors.New("someone else is already controlling this session")
	}
	s.human = true
	s.notify()
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.human = false
		s.lastUsed = time.Now()
		s.notify()
	}), nil
}

func (s *Session) touch() {
	s.mu.Lock()
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

// Idle is how long the session has been unused; zero while busy or controlled
// by a human.
func (s *Session) Idle() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.human || len(s.act) > 0 {
		return 0
	}
	return time.Since(s.lastUsed)
}

// Done is closed when the session ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Close saves the session's profile, if it has one, and destroys everything
// else. An error means that the profile was not saved.
func (s *Session) Close() (err error) {
	s.mgr.mu.Lock()
	open := s.mgr.sessions[s.ID] == s
	delete(s.mgr.sessions, s.ID)
	s.mgr.mu.Unlock()
	if !open { // someone else is closing it, perhaps still saving the cookies
		<-s.done
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = s.saveProfile(ctx); err != nil {
		s.mgr.log.Error("profile not saved", "session", s.ID, "err", err)
		err = fmt.Errorf("profile %q was not saved: %w", s.Profile, err)
	}
	cdp.Call(ctx, s.proc.conn.Root(), target.DisposeBrowserContext, target.DisposeBrowserContextParams{BrowserContextID: s.contextID})
	if s.browser != nil {
		cdp.Call(ctx, s.proc.conn.Root(), target.DetachFromTarget, target.DetachFromTargetParams{SessionID: s.browser.ID()})
	}
	s.dispose()
	return err
}

// dispose releases local state only.
func (s *Session) dispose() {
	s.closeOnce.Do(func() {
		close(s.done)
		os.RemoveAll(s.dir)
		os.RemoveAll(s.uploads)
		s.mgr.releaseProfile(s.profilePath)
	})
}
