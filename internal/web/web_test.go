package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/denysvitali/browser-mcp/internal/browser"
)

// setup starts a real Chromium with one session on a page, plus the UI.
func setup(t *testing.T, page string) (ui *httptest.Server, s *browser.Session) {
	t.Helper()
	path := os.Getenv("BROWSER_MCP_CHROMIUM")
	if path == "" {
		t.Skip("BROWSER_MCP_CHROMIUM is not set")
	}
	m, err := browser.Start(t.Context(), browser.Options{
		Chromium: path, NoSandbox: os.Getenv("BROWSER_MCP_NO_SANDBOX") == "true", DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, page)
	}))
	t.Cleanup(site.Close)
	if s, err = m.Create(t.Context(), "alice", "demo", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Do(t.Context(), "navigate", site.URL, func(ctx context.Context, tab *browser.Tab) error { return tab.Navigate(ctx, site.URL) }); err != nil {
		t.Fatal(err)
	}
	ui = httptest.NewServer(Handler(m, slog.New(slog.DiscardHandler)))
	t.Cleanup(ui.Close)
	return ui, s
}

func dial(t *testing.T, ui *httptest.Server, path, origin string) (*websocket.Conn, error) {
	t.Helper()
	c, _, err := websocket.Dial(t.Context(), ui.URL+path, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
	if err == nil {
		c.SetReadLimit(-1)
		t.Cleanup(func() { c.CloseNow() })
	}
	return c, err
}

func post(t *testing.T, url, body string, header http.Header) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	return r.StatusCode
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func TestListLogAndHeaders(t *testing.T) {
	t.Parallel()
	ui, s := setup(t, `<title><b>hi</b></title>`)
	get := func(path string, v any) http.Header {
		t.Helper()
		r, err := http.Get(ui.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		body, _ := io.ReadAll(r.Body)
		if r.StatusCode != 200 {
			t.Fatalf("%s: %s", path, r.Status)
		}
		if v != nil {
			if err := json.Unmarshal(body, v); err != nil {
				t.Fatal(err)
			}
		}
		return r.Header
	}
	var list struct{ Sessions []sessionInfo }
	get("/api/sessions", &list)
	if len(list.Sessions) != 1 {
		t.Fatalf("got %+v", list)
	}
	got := list.Sessions[0]
	if got.ID != s.ID || got.Owner != "alice" || got.Name != "demo" || got.State.Title != "<b>hi</b>" || got.LastAction.Action != "navigate" {
		t.Fatalf("got %+v", got)
	}
	var log []browser.LogEntry
	if get("/api/sessions/"+s.ID+"/log", &log); len(log) != 1 {
		t.Fatalf("log %+v", log)
	}
	h := get("/", nil)
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q", csp)
	}
	if h.Get("X-Frame-Options") != "DENY" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", h)
	}
	for _, file := range []string{"/app.js", "/live.js", "/control.js", "/style.css", "/icon.svg"} {
		get(file, nil)
	}
}

func TestFrames(t *testing.T) {
	t.Parallel()
	ui, s := setup(t, `static`)
	c, err := dial(t, ui, "/api/sessions/"+s.ID+"/frames", ui.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var size struct{ Width, Height int }
	if err := wsjson.Read(ctx, c, &size); err != nil || size.Width != 1280 || size.Height != 800 {
		t.Fatalf("%+v %v", size, err)
	}
	kind, data, err := c.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || http.DetectContentType(data) != "image/jpeg" {
		t.Fatalf("%v %v", kind, err)
	}
	if code := post(t, ui.URL+"/api/sessions/"+s.ID+"/kill", "", nil); code != http.StatusNoContent {
		t.Fatalf("kill: %d", code)
	}
	for err == nil {
		_, _, err = c.Read(ctx)
	}
	if websocket.CloseStatus(err) != closeEnded {
		t.Fatalf("got %v", err)
	}
}

func TestControl(t *testing.T) {
	t.Parallel()
	ui, s := setup(t, `<title>a</title><script>onmousedown = () => { document.title = prompt('name?') }</script>`)
	path := "/api/sessions/" + s.ID + "/control"
	human := func() bool { return s.State(t.Context()).HumanControl }
	c, err := dial(t, ui, path, ui.URL)
	if err != nil {
		t.Fatal(err)
	}
	var ready struct{ Control bool }
	if err := wsjson.Read(t.Context(), c, &ready); err != nil || !ready.Control || !human() {
		t.Fatalf("%+v %v", ready, err)
	}

	other, err := dial(t, ui, path, ui.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := other.Read(t.Context()); websocket.CloseStatus(err) != closeBusy {
		t.Fatalf("second takeover: %v", err)
	}

	if err := wsjson.Write(t.Context(), c, browser.HumanInput{Type: "mousedown", X: 5, Y: 5, Button: "left"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "dialog", func() bool { return s.State(t.Context()).Dialog != nil })
	if code := post(t, ui.URL+"/api/sessions/"+s.ID+"/dialog", `{"accept":true,"text":"bob"}`, nil); code != http.StatusNoContent {
		t.Fatalf("dialog: %d", code)
	}
	eventually(t, "answer", func() bool { return s.State(t.Context()).Title == "bob" })

	c.CloseNow() // as when the window or the network goes away
	eventually(t, "release", func() bool { return !human() })
}

func TestCrossOriginIsRejected(t *testing.T) {
	t.Parallel()
	ui, s := setup(t, `x`)
	base := "/api/sessions/" + s.ID
	for _, h := range []http.Header{{"Origin": {"https://evil.example"}}, {"Sec-Fetch-Site": {"cross-site"}}} {
		for _, path := range []string{"/kill", "/dialog", "/tabs/t1/close", "/tabs/t1/activate"} {
			if code := post(t, ui.URL+base+path, "{}", h); code != http.StatusForbidden {
				t.Errorf("%s with %v: %d", path, h, code)
			}
		}
	}
	for _, path := range []string{"/frames", "/control"} {
		if _, err := dial(t, ui, base+path, "https://evil.example"); err == nil {
			t.Errorf("%s accepted a foreign origin", path)
		}
	}
	if st := s.State(t.Context()); st.HumanControl || len(st.Tabs) != 1 {
		t.Fatalf("state changed: %+v", st)
	}
	if code := post(t, ui.URL+base+"/tabs/t1/activate", "", http.Header{"Origin": {ui.URL}}); code != http.StatusNoContent {
		t.Errorf("same origin: %d", code)
	}
}
