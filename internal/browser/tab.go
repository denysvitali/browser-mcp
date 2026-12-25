package browser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/inspector"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

// Tab is one page target. Cross-origin iframes run in other processes and have
// sessions of their own; same-process iframes share their parent's.
type Tab struct {
	ID string // short id shown to agents, e.g. "t1"

	s        *Session
	targetID target.ID
	cdp      *cdpconn.Session

	mu          sync.Mutex
	frames      map[cdp.FrameID]*cdpconn.Session // out-of-process iframes only
	loading     bool
	fresh       bool // the latest load has produced a new document
	ready       bool // the document is parsed
	httpStatus  int  // of the document, if it is an error
	statusKnown bool
	quiet       bool // its network activity has died down once, so scripts likely rendered
	crashed     bool
	dialog      *Dialog
	onStop      map[int]func(error) // called when a dialog or crash blocks the page
	nextID      int
	refs        map[string]ref // last assigned element refs, see snapshot.go
}

// Dialog is an open alert, confirm, prompt or beforeunload dialog.
type Dialog struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Default string `json:"default,omitempty"`

	cdp *cdpconn.Session
}

func on() *bool { v := true; return &v }

// attachTab adopts a new page, which is paused until it is fully set up.
func (s *Session) attachTab(c *cdpconn.Session, info *target.Info) {
	t := &Tab{s: s, targetID: info.TargetID, cdp: c, frames: map[cdp.FrameID]*cdpconn.Session{}, onStop: map[int]func(error){}, refs: map[string]ref{}, ready: true, quiet: true}
	s.addFrame(t.mainFrame())
	ctx, cancel := context.WithTimeout(s.context(), actionTimeout)
	defer cancel()
	c.Listen(func(m string, p jsonv2.Value) { t.onEvent(c, m, p) })
	b := &cdpconn.Batch{Session: c}
	err := errors.Join(
		t.setup(ctx, b),
		second(cdp.Call(ctx, b, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
			Width: int64(s.mgr.opt.Width), Height: int64(s.mgr.opt.Height), DeviceScaleFactor: 1,
		})),
		// Hidden tabs otherwise stop rendering, which breaks screenshots and the live view.
		second(cdp.Call(ctx, b, emulation.SetFocusEmulationEnabled, emulation.SetFocusEmulationEnabledParams{Enabled: true})),
		second(cdp.Call(ctx, b, inspector.Enable, cdp.Empty{})),
		second(cdp.Call(ctx, b, runtime.RunIfWaitingForDebugger, cdp.Empty{})),
		b.Wait(),
	)
	if err != nil && !errors.Is(err, cdpconn.ErrDetached) {
		s.mgr.log.Warn("tab setup failed", "session", s.ID, "err", err)
	}
	s.mu.Lock()
	s.nextTab++
	t.ID = fmt.Sprintf("t%d", s.nextTab)
	s.tabs = append(s.tabs, t)
	s.active = t
	s.notify()
	s.mu.Unlock()

	<-c.Done()
	s.mu.Lock()
	s.tabs = slices.DeleteFunc(s.tabs, func(o *Tab) bool { return o == t })
	if s.active == t {
		s.active = nil
		if n := len(s.tabs); n > 0 {
			s.active = s.tabs[n-1]
		}
	}
	s.notify()
	s.mu.Unlock()
}

func second[T any](_ T, err error) error { return err }

// setup enables events on a page or iframe session and attaches its own
// out-of-process iframes.
func (t *Tab) setup(ctx context.Context, c cdp.Session) error {
	return errors.Join(
		second(cdp.Call(ctx, c, page.Enable, page.EnableParams{})),
		second(cdp.Call(ctx, c, page.SetLifecycleEventsEnabled, page.SetLifecycleEventsEnabledParams{Enabled: true})),
		second(cdp.Call(ctx, c, target.SetAutoAttach, target.SetAutoAttachParams{
			AutoAttach: true, WaitForDebuggerOnStart: true, Flatten: on(),
			Filter: target.Filter{{Type: "iframe"}},
		})),
	)
}

func (t *Tab) onEvent(c *cdpconn.Session, method string, params jsonv2.Value) {
	switch method {
	case target.AttachedToTarget.Method:
		var ev target.EventAttachedToTarget
		if jsonv2.Unmarshal(params, &ev) != nil {
			return
		}
		child := c.Child(ev.SessionID)
		frame := cdp.FrameID(ev.TargetInfo.TargetID) // iframe targets reuse the frame's id
		t.s.addFrame(frame)
		child.Listen(func(m string, p jsonv2.Value) { t.onEvent(child, m, p) })
		t.mu.Lock()
		t.frames[frame] = child
		t.mu.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(t.s.context(), actionTimeout)
			b := &cdpconn.Batch{Session: child}
			t.setup(ctx, b)
			cdp.Call(ctx, b, runtime.RunIfWaitingForDebugger, cdp.Empty{})
			b.Wait()
			cancel()
			<-child.Done()
			t.mu.Lock()
			if t.frames[frame] == child {
				delete(t.frames, frame)
			}
			t.mu.Unlock()
		}()
	case page.FrameAttached.Method:
		var ev page.EventFrameAttached
		if jsonv2.Unmarshal(params, &ev) == nil {
			t.s.addFrame(ev.FrameID)
		}
	case page.FrameStartedLoading.Method, page.FrameStoppedLoading.Method:
		var ev struct {
			FrameID cdp.FrameID `json:"frameId"`
		}
		if jsonv2.Unmarshal(params, &ev) == nil && ev.FrameID == t.mainFrame() {
			t.mu.Lock()
			if t.loading = method == page.FrameStartedLoading.Method; t.loading {
				t.fresh, t.ready, t.quiet = false, false, false
			} else {
				t.ready = true
				t.quiet = t.quiet || !t.fresh // such as a download: the old document stays
			}
			t.mu.Unlock()
			t.notify()
		}
	case page.LifecycleEvent.Method:
		var ev page.EventLifecycleEvent
		if jsonv2.Unmarshal(params, &ev) != nil || ev.FrameID != t.mainFrame() {
			return
		}
		t.mu.Lock()
		switch ev.Name {
		case "init":
			t.fresh, t.httpStatus, t.statusKnown = true, 0, false
		case "DOMContentLoaded":
			t.ready = t.ready || t.fresh
		case "networkAlmostIdle":
			t.quiet = t.quiet || t.fresh // otherwise it is about the previous document
		}
		t.mu.Unlock()
		t.notify()
	case page.JavascriptDialogOpening.Method:
		var ev page.EventJavascriptDialogOpening
		if jsonv2.Unmarshal(params, &ev) != nil {
			return
		}
		t.mu.Lock()
		t.dialog = &Dialog{Type: string(ev.Type), Message: ev.Message, Default: ev.DefaultPrompt, cdp: c}
		t.interrupt(errInterrupted)
		t.mu.Unlock()
		t.notify()
	case inspector.TargetCrashed.Method, inspector.TargetReloadedAfterCrash.Method:
		if c != t.cdp { // a crashed iframe is just missing from snapshots
			return
		}
		t.mu.Lock()
		if t.crashed = method == inspector.TargetCrashed.Method; t.crashed {
			t.loading, t.ready, t.quiet, t.dialog = false, true, true, nil
			t.interrupt(ErrCrashed)
		}
		t.mu.Unlock()
		t.notify()
	case page.JavascriptDialogClosed.Method:
		t.mu.Lock()
		t.dialog = nil
		t.mu.Unlock()
		t.notify()
	}
}

func (t *Tab) notify() {
	t.s.mu.Lock()
	t.s.notify()
	t.s.mu.Unlock()
}

// mainFrame is the top frame's id, which Chromium keeps equal to the target's.
func (t *Tab) mainFrame() cdp.FrameID { return cdp.FrameID(t.targetID) }

// session returns the CDP session that serves a frame, given the session of
// its parent frame.
func (t *Tab) session(frame cdp.FrameID, parent *cdpconn.Session) *cdpconn.Session {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.frames[frame]; c != nil {
		return c
	}
	return parent
}

// interrupt stops running actions. t.mu must be held.
func (t *Tab) interrupt(why error) {
	for _, fn := range t.onStop {
		fn(why)
	}
}

// guard registers fn to run when the page gets blocked, and fails if it is.
// Only loading a page is possible after a crash.
func (t *Tab) guard(loads bool, fn func(error)) (stop func(), err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.crashed && !loads:
		return nil, ErrCrashed
	case t.dialog != nil:
		return nil, ErrDialogOpen
	}
	id := t.nextID
	t.nextID++
	t.onStop[id] = fn
	return func() {
		t.mu.Lock()
		delete(t.onStop, id)
		t.mu.Unlock()
	}, nil
}

func (t *Tab) status() (*Dialog, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dialog, t.loading
}

// info asks the browser process, so it works while a dialog blocks the page.
func (t *Tab) info(ctx context.Context) TabInfo {
	i := TabInfo{ID: t.ID}
	if r, err := cdp.Call(ctx, t.s.proc.conn.Root(), target.GetTargetInfo, target.GetTargetInfoParams{TargetID: t.targetID}); err == nil {
		i.URL, i.Title = r.TargetInfo.URL, r.TargetInfo.Title
	}
	return i
}

// CheckURL allows only web pages: file:, chrome: and the like would expose the
// host and the browser itself.
func CheckURL(raw string) error {
	if raw == "about:blank" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("unsupported URL %q: use a full http:// or https:// URL", raw)
	}
	return nil
}

// Navigate loads a URL and waits for it, within limits.
func (t *Tab) Navigate(ctx context.Context, rawURL string) error {
	if err := CheckURL(rawURL); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	r, err := cdp.Call(ctx, t.cdp, page.Navigate, page.NavigateParams{URL: rawURL})
	if err != nil {
		return err
	}
	if err := t.Settle(ctx); err != nil { // even on failure, as an error page loads
		return err
	}
	if r.ErrorText != "" && !r.IsDownload {
		return fmt.Errorf("could not load %s: %s", rawURL, t.explain(rawURL, r.ErrorText))
	}
	return nil
}

// explain replaces Chromium's generic error for a connection that the egress
// proxy refused.
func (t *Tab) explain(rawURL, chromium string) string {
	u, err := url.Parse(rawURL)
	if err != nil || t.s.mgr.opt.ProxyFailure == nil || !strings.Contains(chromium, "TUNNEL") {
		return chromium
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	if why := t.s.mgr.opt.ProxyFailure(net.JoinHostPort(u.Hostname(), port)); why != "" {
		return why
	}
	return chromium
}

// Back and Forward move through history; Reload reloads the page.
func (t *Tab) Back(ctx context.Context) error    { return t.travel(ctx, -1) }
func (t *Tab) Forward(ctx context.Context) error { return t.travel(ctx, 1) }

func (t *Tab) travel(ctx context.Context, delta int) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	h, err := cdp.Call(ctx, t.cdp, page.GetNavigationHistory, cdp.Empty{})
	if err != nil {
		return err
	}
	i := int(h.CurrentIndex) + delta
	if i < 0 || i >= len(h.Entries) {
		return errors.New("no page in that direction")
	}
	if _, err := cdp.Call(ctx, t.cdp, page.NavigateToHistoryEntry, page.NavigateToHistoryEntryParams{EntryID: h.Entries[i].ID}); err != nil {
		return err
	}
	return t.Settle(ctx)
}

func (t *Tab) Reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	if _, err := cdp.Call(ctx, t.cdp, page.Reload, page.ReloadParams{}); err != nil {
		return err
	}
	return t.Settle(ctx)
}

// Settle gives the page a moment to react to an action, then waits for any
// navigation it caused: first for the document, then briefly for scripts to
// render it. Waiting for all resources would be pointless, as some pages never
// finish. Running out of time is not an error; State reports a loading page.
func (t *Tab) Settle(ctx context.Context) error {
	select {
	case <-time.After(150 * time.Millisecond):
	case <-t.cdp.Done(): // the action closed this tab
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	if err := t.await(ctx, 10*time.Second, func() bool { return t.ready }); err != nil {
		return err
	}
	if err := t.await(ctx, 2*time.Second, func() bool { return t.quiet }); err != nil {
		return err
	}
	t.readStatus(ctx)
	return nil
}

// readStatus asks a new document for its HTTP status. Failing is harmless.
func (t *Tab) readStatus(ctx context.Context) {
	t.mu.Lock()
	known := t.statusKnown
	t.statusKnown = true
	t.mu.Unlock()
	if known {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	f := &frame{id: t.mainFrame(), session: t.cdp}
	world, err := f.world(ctx)
	if err != nil {
		return
	}
	r, err := cdp.Call(ctx, t.cdp, runtime.Evaluate, runtime.EvaluateParams{
		Expression: `performance.getEntriesByType("navigation")[0]?.responseStatus ?? 0`, ContextID: world, ReturnByValue: on(),
	})
	var status int
	if err != nil || jsonv2.Unmarshal(r.Result.Value, &status) != nil || status < 400 {
		return
	}
	t.mu.Lock()
	t.httpStatus = status
	t.mu.Unlock()
}

// await waits until cond, evaluated with t.mu held, is true, the tab is gone or
// the limit has passed.
func (t *Tab) await(ctx context.Context, limit time.Duration, cond func() bool) error {
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := t.s.waitFor(wait, func() bool {
		t.mu.Lock()
		defer t.mu.Unlock()
		return cond() || !slices.Contains(t.s.tabs, t)
	})
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// HandleDialog answers the open dialog. text is only used by prompts.
func (s *Session) HandleDialog(ctx context.Context, accept bool, text string) error {
	return s.handleDialog(ctx, "handle_dialog", false, accept, text)
}

// HumanDialog is HandleDialog for the web UI, so human control does not refuse it.
func (s *Session) HumanDialog(ctx context.Context, accept bool, text string) error {
	return s.handleDialog(ctx, "human_dialog", true, accept, text)
}

func (s *Session) handleDialog(ctx context.Context, action string, byHuman, accept bool, text string) (err error) {
	start := time.Now()
	defer func() { s.record(start, action, fmt.Sprintf("accept=%t", accept), err) }()
	s.mu.Lock()
	t, human := s.active, s.human
	s.lastUsed = time.Now()
	s.mu.Unlock()
	if human && !byHuman {
		return ErrHumanControl
	}
	if t == nil {
		return errors.New("no dialog is open")
	}
	return t.answerDialog(ctx, accept, text)
}

func (t *Tab) answerDialog(ctx context.Context, accept bool, text string) error {
	d, _ := t.status()
	if d == nil {
		return errors.New("no dialog is open")
	}
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	if _, err := cdp.Call(ctx, d.cdp, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: accept, PromptText: text}); err != nil {
		return err
	}
	t.mu.Lock()
	if t.dialog == d {
		t.dialog = nil
	}
	t.mu.Unlock()
	return t.Settle(ctx)
}
