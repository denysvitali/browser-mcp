package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/runtime"
)

// newManager starts a real Chromium, or skips when none is configured.
func newManager(t *testing.T, edit func(*Options)) *Manager {
	t.Helper()
	path := os.Getenv("BROWSER_MCP_CHROMIUM")
	if path == "" {
		t.Skip("BROWSER_MCP_CHROMIUM is not set")
	}
	opt := Options{Chromium: path, Xvfb: os.Getenv("BROWSER_MCP_XVFB"), NoSandbox: os.Getenv("BROWSER_MCP_NO_SANDBOX") == "true", DataDir: t.TempDir()}
	if edit != nil {
		edit(&opt)
	}
	m, err := Start(t.Context(), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func newSession(t *testing.T, m *Manager) *Session {
	t.Helper()
	s, err := m.Create(t.Context(), "owner", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// serve hosts pages by path. Its URL uses 127.0.0.1; the same server under
// "localhost" is a different site, which makes iframes out-of-process.
func serve(t *testing.T, pages map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func navigate(t *testing.T, s *Session, url string) {
	t.Helper()
	if err := s.Do(t.Context(), "navigate", url, func(ctx context.Context, tab *Tab) error { return tab.Navigate(ctx, url) }); err != nil {
		t.Fatal(err)
	}
}

// evalGesture runs script as if from a user gesture, which popups require.
func evalGesture(ctx context.Context, tab *Tab, script string) error {
	_, err := cdp.Call(ctx, tab.cdp, runtime.Evaluate, runtime.EvaluateParams{Expression: script, UserGesture: on()})
	return err
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func TestSessionsAreIsolated(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Path != "/favicon.ico" {
			seen[r.URL.Path] = r.Header.Get("Cookie")
		}
		mu.Unlock()
		if r.URL.Path == "/set" {
			http.SetCookie(w, &http.Cookie{Name: "who", Value: "a", Path: "/"})
		}
		fmt.Fprint(w, "<title>ok</title>")
	}))
	defer srv.Close()
	m := newManager(t, nil)
	a, b := newSession(t, m), newSession(t, m)
	navigate(t, a, srv.URL+"/set")
	navigate(t, a, srv.URL+"/a")
	navigate(t, b, srv.URL+"/b")
	if seen["/a"] != "who=a" || seen["/b"] != "" {
		t.Fatalf("cookies leaked or lost: %v", seen)
	}
	if st := a.State(t.Context()); st.Title != "ok" || st.URL != srv.URL+"/a" || st.Loading {
		t.Fatalf("state %+v", st)
	}
}

func TestOwnershipAndLimits(t *testing.T) {
	t.Parallel()
	m := newManager(t, func(o *Options) { o.MaxPerOwner = 1; o.MaxTotal = 2 })
	s := newSession(t, m)
	if _, err := m.Get("other", s.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner got %v", err)
	}
	if _, err := m.Create(t.Context(), "owner", "", ""); !errors.Is(err, ErrLimit) {
		t.Fatalf("per-owner limit: %v", err)
	}
	if _, err := m.Create(t.Context(), "other", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(t.Context(), "third", "", ""); !errors.Is(err, ErrLimit) {
		t.Fatalf("total limit: %v", err)
	}
	s.Close()
	if _, err := m.Create(t.Context(), "owner", "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestIdleSessionsExpire(t *testing.T) {
	t.Parallel()
	m := newManager(t, func(o *Options) { o.IdleTimeout = 500 * time.Millisecond })
	newSession(t, m)
	eventually(t, "session expiry", func() bool { return len(m.All()) == 0 })
}

func TestCrashLosesSessionsButRecovers(t *testing.T) {
	t.Parallel()
	m := newManager(t, nil)
	s := newSession(t, m)
	syscall.Kill(-s.proc.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-s.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("session survived the crash")
	}
	newSession(t, m)
}

func TestPopupBecomesActiveTab(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/pop": `<title>pop</title>`})
	m := newManager(t, nil)
	s := newSession(t, m)
	navigate(t, s, srv.URL+"/pop")
	if err := s.Do(t.Context(), "x", "", func(ctx context.Context, tab *Tab) error {
		return evalGesture(ctx, tab, `window.open("/pop?2","_blank","width=300,height=200"); 0`)
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "popup", func() bool { return len(s.State(t.Context()).Tabs) == 2 })
	eventually(t, "popup url", func() bool { return s.State(t.Context()).URL == srv.URL+"/pop?2" })
	st := s.State(t.Context())
	if !st.Tabs[1].Active {
		t.Fatalf("popup not active: %+v", st)
	}
	if err := s.CloseTab(t.Context(), st.Tabs[1].ID); err != nil {
		t.Fatal(err)
	}
	if st := s.State(t.Context()); len(st.Tabs) != 1 || !st.Tabs[0].Active {
		t.Fatalf("after close: %+v", st)
	}
	// Closing the last tab must not strand the session.
	if err := s.CloseTab(t.Context(), st.Tabs[0].ID); err != nil {
		t.Fatal(err)
	}
	navigate(t, s, srv.URL+"/pop")
}

func TestDialogInterruptsAction(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/": `<title>a</title><script>document.title = String(confirm("sure?"))</script>`})
	m := newManager(t, nil)
	s := newSession(t, m)
	navigate(t, s, srv.URL)
	eventually(t, "dialog", func() bool { return s.State(t.Context()).Dialog != nil })
	err := s.Do(t.Context(), "x", "", func(context.Context, *Tab) error { return nil })
	if !errors.Is(err, ErrDialogOpen) {
		t.Fatalf("got %v", err)
	}
	if err := s.HandleDialog(t.Context(), true, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "answer", func() bool { return s.State(t.Context()).Title == "true" })
}

func TestDownloads(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="../../evil.apk"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		io.WriteString(w, strings.Repeat("x", map[string]int{"/small": 100, "/big": 5000}[r.URL.Path]))
	}))
	defer srv.Close()
	m := newManager(t, func(o *Options) { o.MaxDownloadBytes = 1000 })
	a, b := newSession(t, m), newSession(t, m)
	navigate(t, a, srv.URL+"/small")
	eventually(t, "download", func() bool { d := a.Downloads(); return len(d) == 1 && d[0].State == "completed" })
	d := a.Downloads()[0]
	if strings.Contains(d.Name, "/") {
		t.Fatalf("unsafe name %q", d.Name)
	}
	f, _, err := a.OpenDownload(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if body, _ := io.ReadAll(f); len(body) != 100 {
		t.Fatalf("got %d bytes", len(body))
	}
	if len(b.Downloads()) != 0 {
		t.Fatal("download leaked into another session")
	}
	navigate(t, a, srv.URL+"/big")
	eventually(t, "limit", func() bool { d := a.Downloads(); return len(d) == 2 && d[1].Error != "" })
	if _, _, err := a.OpenDownload(a.Downloads()[1].ID); err == nil {
		t.Fatal("oversized download is readable")
	}
}

func TestCrossOriginIframesGetSessions(t *testing.T) {
	t.Parallel()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/" {
			fmt.Fprintf(w, `<iframe src="%s/frame"></iframe>`, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1))
		} else {
			fmt.Fprint(w, "inside")
		}
	}))
	defer srv.Close()
	m := newManager(t, nil)
	s := newSession(t, m)
	navigate(t, s, srv.URL)
	eventually(t, "iframe session", func() bool {
		s.active.mu.Lock()
		defer s.active.mu.Unlock()
		return len(s.active.frames) == 1
	})
}

func TestHumanControlPausesAgent(t *testing.T) {
	t.Parallel()
	m := newManager(t, nil)
	s := newSession(t, m)
	release, err := s.TakeControl()
	if err != nil {
		t.Fatal(err)
	}
	nop := func(context.Context, *Tab) error { return nil }
	if err := s.Do(t.Context(), "x", "", nop); !errors.Is(err, ErrHumanControl) {
		t.Fatalf("got %v", err)
	}
	if err := s.Observe(t.Context(), "x", "", nop); err != nil {
		t.Fatal(err)
	}
	release()
	if err := s.Do(t.Context(), "x", "", nop); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserLooksOrdinary(t *testing.T) {
	t.Parallel()
	s := open(t, `<title>check</title>`)
	if got := evalJSON(t, s, `navigator.userAgent`); strings.Contains(got, "Headless") {
		t.Errorf("user agent says headless: %s", got)
	}
	if got := evalJSON(t, s, `navigator.webdriver`); got != "false" {
		t.Errorf("navigator.webdriver is %s", got)
	}
}

func TestCheckURL(t *testing.T) {
	t.Parallel()
	for url, ok := range map[string]bool{
		"https://example.com": true, "http://a/b?c": true, "about:blank": true,
		"file:///etc/passwd": false, "chrome://version": false, "view-source:http://a": false,
		"javascript:alert(1)": false, "data:text/html,x": false, "example.com": false, "http://": false,
	} {
		if got := CheckURL(url) == nil; got != ok {
			t.Errorf("%s: allowed=%t", url, got)
		}
	}
}
