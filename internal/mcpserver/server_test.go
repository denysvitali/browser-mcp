package mcpserver

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/denysvitali/browser-mcp/internal/browser"
)

// newServer serves MCP backed by a real Chromium, or skips when none is configured.
func newServer(t *testing.T, opt Options) (*httptest.Server, *browser.Manager) {
	t.Helper()
	path := os.Getenv("BROWSER_MCP_CHROMIUM")
	if path == "" {
		t.Skip("BROWSER_MCP_CHROMIUM is not set")
	}
	profiles := ""
	if opt.Profiles {
		profiles = t.TempDir()
	}
	m, err := browser.Start(t.Context(), browser.Options{
		ProfilesDir: profiles, Chromium: path, NoSandbox: os.Getenv("BROWSER_MCP_NO_SANDBOX") == "true", DataDir: t.TempDir(), Logger: opt.Logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	opt.Manager = m
	srv := httptest.NewServer(New(opt))
	t.Cleanup(srv.Close)
	return srv, m
}

// from returns an HTTP client that connects from the given loopback address.
func from(t *testing.T, ip string) *http.Client {
	tr := &http.Transport{DialContext: (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}).DialContext}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func connect(t *testing.T, srv *httptest.Server, c *http.Client) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: c, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

type args = map[string]any

func call(t *testing.T, cs *mcp.ClientSession, tool string, a args) (string, bool) {
	t.Helper()
	r, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: a})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range r.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			b.WriteString(c.Text)
		case *mcp.ImageContent:
			fmt.Fprintf(&b, "%s, %d bytes", c.MIMEType, len(c.Data))
		}
	}
	return b.String(), r.IsError
}

func ok(t *testing.T, cs *mcp.ClientSession, tool string, a args, want ...string) string {
	t.Helper()
	out, failed := call(t, cs, tool, a)
	if failed {
		t.Fatalf("%s failed: %s", tool, out)
	}
	contains(t, tool, out, want)
	return out
}

func fails(t *testing.T, cs *mcp.ClientSession, tool string, a args, want ...string) {
	t.Helper()
	out, failed := call(t, cs, tool, a)
	if !failed {
		t.Fatalf("%s succeeded: %s", tool, out)
	}
	contains(t, tool, out, want)
}

func contains(t *testing.T, what, out string, want []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("%s: no %q in:\n%s", what, w, out)
		}
	}
}

func match(t *testing.T, pattern, s string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("no %s in:\n%s", pattern, s)
	}
	return m[1]
}

func create(t *testing.T, cs *mcp.ClientSession, a args) string {
	t.Helper()
	return match(t, `session_id: (\w+)`, ok(t, cs, "session_create", a))
}

func pages(t *testing.T, byPath map[string]string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := strings.CutPrefix(r.URL.Path, "/file/"); ok {
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
			io.WriteString(w, byPath[r.URL.Path])
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, byPath[r.URL.Path])
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestToolList(t *testing.T) {
	t.Parallel()
	want := []string{"click", "downloads", "drag", "handle_dialog", "history", "hover", "navigate", "press_key", "screenshot",
		"scroll", "select_option", "session_close", "session_create", "session_list", "snapshot", "tabs", "type", "upload_file", "wait_for"}
	for _, optional := range []bool{false, true} {
		srv := httptest.NewServer(New(Options{Evaluate: optional, Profiles: optional}))
		defer srv.Close()
		r, err := connect(t, srv, nil).ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range r.Tools {
			got = append(got, tool.Name)
			schema := tool.InputSchema.(map[string]any)
			required, _ := schema["required"].([]any)
			if perSession := !slices.Contains([]string{"session_create", "session_list", "profile_delete"}, tool.Name); slices.Contains(required, any("session_id")) != perSession {
				t.Errorf("%s: required %v", tool.Name, required)
			}
			props, _ := schema["properties"].(map[string]any)
			for name, p := range props {
				if p.(map[string]any)["description"] == nil {
					t.Errorf("%s.%s has no description", tool.Name, name)
				}
			}
			if tool.Description == "" || tool.Annotations == nil {
				t.Errorf("%s lacks a description or annotations", tool.Name)
			}
			if _, ok := props["profile"]; tool.Name == "session_create" && (ok != optional || props["url"] == nil) {
				t.Errorf("session_create takes %v", props)
			}
			if tool.Name == "click" {
				if x := props["x"].(map[string]any); x["type"] != "number" {
					t.Errorf("click.x: %v", x)
				}
				if b := props["button"].(map[string]any); fmt.Sprint(b["enum"]) != "[left right middle]" {
					t.Errorf("click.button: %v", b)
				}
			}
		}
		slices.Sort(got)
		all := want
		if optional {
			all = append(slices.Clone(want), "evaluate", "profile_delete")
			slices.Sort(all)
		}
		if !slices.Equal(got, all) {
			t.Errorf("tools %v, want %v", got, all)
		}
	}
}

func TestArgumentValidation(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(New(Options{})) // arguments are checked before the session
	defer srv.Close()
	cs := connect(t, srv, nil)
	for _, tt := range []struct {
		tool string
		args args
		want string
	}{
		{"click", args{}, "pass ref, or both x and y"},
		{"click", args{"x": 0}, "pass ref, or both x and y"},
		{"click", args{"y": 5}, "pass ref, or both x and y"},
		{"click", args{"ref": "e1", "x": 0, "y": 0}, "not both"},
		{"click", args{"ref": "e1", "y": 0}, "not both"},
		{"click", args{"x": -1, "y": 0}, "negative"},
		{"click", args{"ref": "e1", "button": "side"}, "button"},
		{"click", args{"ref": "e1", "colour": "red"}, "colour"},
		{"drag", args{"from_ref": "e1"}, "pass to_ref, or both to_x and to_y"},
		{"drag", args{"from_x": 0, "to_ref": "e1"}, "pass from_ref"},
		{"navigate", args{"url": "file:///etc/passwd"}, "unsupported URL"},
		{"scroll", args{"direction": "down", "amount": -5}, "positive"},
		{"screenshot", args{"ref": "e1", "full_page": true}, "not both"},
		{"wait_for", args{}, "at least one"},
		{"wait_for", args{"text": "a", "timeout_seconds": 61}, "between"},
		{"tabs", args{"action": "close"}, "tab_id"},
	} {
		tt.args["session_id"] = "s"
		fails(t, cs, tt.tool, tt.args, tt.want)
	}
	zero := 0.0
	if p, err := point("", "", &zero, &zero); err != nil || p != (browser.Point{}) {
		t.Errorf("0,0: %v, %v", p, err)
	}
}

func TestSessionOutlivesConnection(t *testing.T) {
	t.Parallel()
	site := pages(t, map[string]string{"/a": "<title>First</title>", "/b": "<title>Second</title>"})
	srv, _ := newServer(t, Options{})

	cs := connect(t, srv, nil)
	ok(t, cs, "session_list", nil, "No open sessions")
	out := ok(t, cs, "session_create", args{"name": "work", "url": site.URL + "/a"}, `Title: "First"`)
	id := match(t, `session_id: (\w+)`, out)
	cs.Close()

	cs = connect(t, srv, nil)
	ok(t, cs, "session_list", nil, id, `"work"`, site.URL+"/a")
	out = ok(t, cs, "navigate", args{"session_id": id, "url": site.URL + "/b"}, "URL: "+site.URL+"/b", `Title: "Second"`)
	if strings.Contains(out, "Tabs") || strings.Contains(out, "loading") {
		t.Errorf("wordy state:\n%s", out)
	}
	ok(t, cs, "history", args{"session_id": id, "action": "back"}, "First")
	ok(t, cs, "history", args{"session_id": id, "action": "back"}, "about:blank")
	fails(t, cs, "history", args{"session_id": id, "action": "back"}, "no page in that direction", "URL: ")
	ok(t, cs, "tabs", args{"session_id": id, "action": "list"}, "t1 (active)")
	fails(t, cs, "tabs", args{"session_id": id, "action": "switch", "tab_id": "t9"}, "no tab")
	ok(t, cs, "tabs", args{"session_id": id, "action": "close", "tab_id": "t1"}, "No open tab")
	ok(t, cs, "session_close", args{"session_id": id})
	fails(t, cs, "navigate", args{"session_id": id, "url": site.URL}, "no such session")
}

func TestCreateKeepsSessionWhenLoadFails(t *testing.T) {
	t.Parallel()
	srv, _ := newServer(t, Options{})
	cs := connect(t, srv, nil)
	out := ok(t, cs, "session_create", args{"url": "http://127.0.0.1:1/"}, "failed", "ERR_")
	ok(t, cs, "session_close", args{"session_id": match(t, `session_id: (\w+)`, out)})
	fails(t, cs, "session_create", args{"url": "chrome://version"}, "unsupported URL")
	ok(t, cs, "session_list", nil, "No open sessions")
}

type asUser string

func (u asUser) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-User", string(u))
	return http.DefaultTransport.RoundTrip(r)
}

func TestProfiles(t *testing.T) {
	t.Parallel()
	site := pages(t, map[string]string{"/": `<p id="p"></p><script>p.textContent = "had " + document.cookie; document.cookie = "a=1"</script>`})
	srv, _ := newServer(t, Options{Profiles: true, Clients: Clients{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, Header: "X-User"}})
	alice, bob := connect(t, srv, &http.Client{Transport: asUser("alice")}), connect(t, srv, &http.Client{Transport: asUser("bob")})

	id := match(t, `session_id: (\w+)`, ok(t, alice, "session_create", args{"profile": "news", "url": site.URL}, `"news": 0 cookies`))
	ok(t, alice, "session_list", nil, id, `profile "news"`)
	fails(t, alice, "session_create", args{"profile": "news"}, "in use by session "+id)
	fails(t, alice, "profile_delete", args{"profile": "news"}, "in use by session "+id)
	ok(t, alice, "session_close", args{"session_id": id}, `"news" saved`)
	ok(t, alice, "session_list", nil, "No open sessions", "Saved profiles: news")

	if out := ok(t, bob, "session_list", nil); strings.Contains(out, "news") {
		t.Errorf("bob sees alice's profile:\n%s", out)
	}
	fails(t, bob, "profile_delete", args{"profile": "news"}, "no saved profile")
	ok(t, bob, "session_create", args{"profile": "news"}, `"news": 0 cookies`)

	id = match(t, `session_id: (\w+)`, ok(t, alice, "session_create", args{"profile": "news", "url": site.URL}, `"news": 1 cookies`))
	ok(t, alice, "snapshot", args{"session_id": id}, "had a=1")
	ok(t, alice, "session_close", args{"session_id": id})
	ok(t, alice, "profile_delete", args{"profile": "news"})
	if out := ok(t, alice, "session_list", nil); strings.Contains(out, "news") {
		t.Errorf("profile still there:\n%s", out)
	}
}

func TestOwnersAreIsolated(t *testing.T) {
	t.Parallel()
	content := strings.Repeat("0123456789", 1000)
	site := pages(t, map[string]string{"/file/my app.apk": content})
	srv, _ := newServer(t, Options{Evaluate: true})
	alice, mallory := from(t, "127.0.0.2"), from(t, "127.0.0.3")
	a, b := connect(t, srv, alice), connect(t, srv, mallory)

	id := create(t, a, args{"url": site.URL + "/file/my%20app.apk"})
	ok(t, a, "session_list", nil, id)
	ok(t, b, "session_list", nil, "No open sessions")
	for tool, extra := range map[string]args{
		"session_close": {}, "snapshot": {}, "screenshot": {}, "downloads": {},
		"navigate": {"url": site.URL}, "history": {"action": "reload"}, "click": {"ref": "e1"},
		"drag": {"from_ref": "e1", "to_ref": "e2"}, "type": {"text": "x"}, "press_key": {"key": "Enter"},
		"select_option": {"ref": "e1", "values": []string{"x"}}, "scroll": {"direction": "down"},
		"wait_for": {"text": "x"}, "tabs": {"action": "list"}, "handle_dialog": {"accept": true}, "evaluate": {"script": "1"},
	} {
		extra["session_id"] = id
		fails(t, b, tool, extra, "no such session")
	}

	var out string
	for end := time.Now().Add(30 * time.Second); !strings.Contains(out, "sha256"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no finished download:\n%s", out)
		}
		out = ok(t, a, "downloads", args{"session_id": id})
	}
	contains(t, "downloads", out, []string{`"my app.apk": completed`, "size: 10000 bytes", fmt.Sprintf("%x", sha256.Sum256([]byte(content)))})
	link := match(t, `url: (\S+)`, out)

	get := func(c *http.Client, header http.Header) (*http.Response, string) {
		req, _ := http.NewRequest("GET", link, nil)
		req.Header = header
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}
	resp, body := get(alice, http.Header{})
	if body != content || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Content-Disposition") != `attachment; filename="my app.apk"` {
		t.Errorf("status %d, %d bytes, headers %v", resp.StatusCode, len(body), resp.Header)
	}
	if resp, body = get(alice, http.Header{"Range": {"bytes=5-9"}}); resp.StatusCode != http.StatusPartialContent || body != "56789" {
		t.Errorf("range: %d %q", resp.StatusCode, body)
	}
	// Nobody trusts this peer, so claiming the owner's address must not help.
	if resp, _ = get(mallory, http.Header{"X-Forwarded-For": {"127.0.0.2"}}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("another owner got status %d", resp.StatusCode)
	}
}

func TestDialog(t *testing.T) {
	t.Parallel()
	site := pages(t, map[string]string{"/": `<script>setTimeout(() => { document.title = prompt("Name?", "nobody") }, 0)</script>`})
	srv, m := newServer(t, Options{})
	cs := connect(t, srv, nil)
	id := create(t, cs, args{"url": site.URL})
	sess, err := m.Lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); sess.State(t.Context()).Dialog == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no dialog")
		}
	}
	fails(t, cs, "navigate", args{"session_id": id, "url": site.URL}, "handle_dialog", `"Name?"`, `"nobody"`)
	ok(t, cs, "handle_dialog", args{"session_id": id, "accept": true, "text": "Ada"}, `Title: "Ada"`)
	fails(t, cs, "handle_dialog", args{"session_id": id, "accept": true}, "no dialog is open")
}

func TestPageInteraction(t *testing.T) {
	t.Parallel()
	site := pages(t, map[string]string{"/": `<title>Form</title><input aria-label="Secret"><button onclick="
		document.title = document.querySelector('input').value.length;
		setTimeout(() => document.body.append('Welcome'), 300)">Go</button>`})
	srv, _ := newServer(t, Options{Evaluate: true})
	cs := connect(t, srv, nil)
	id := create(t, cs, args{"url": site.URL})
	out := ok(t, cs, "snapshot", args{"session_id": id}, "untrusted", "Secret", "Go")
	ref := func(line string) string { return match(t, `(?m)^.*`+line+`.*\b(e\d+)\b`, out) }
	ok(t, cs, "type", args{"session_id": id, "ref": ref("Secret"), "text": "12345"})
	ok(t, cs, "click", args{"session_id": id, "ref": ref("Go")}, `Title: "5"`)
	ok(t, cs, "wait_for", args{"session_id": id, "text": "Welcome"})
	fails(t, cs, "wait_for", args{"session_id": id, "text": "Never", "timeout_seconds": 0.3}, `still waiting for the text "Never"`)
	ok(t, cs, "screenshot", args{"session_id": id}, "image/")
	ok(t, cs, "evaluate", args{"session_id": id, "script": "6*7"}, "untrusted", "42")
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func TestTypedTextIsNotLogged(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	srv, m := newServer(t, Options{Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	cs := connect(t, srv, nil)
	id := create(t, cs, nil)
	call(t, cs, "type", args{"session_id": id, "text": "hunter2"})
	call(t, cs, "press_key", args{"session_id": id, "key": "§"})
	sess, err := m.Lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	all := logs.b.String() + fmt.Sprint(sess.Log())
	contains(t, "log", all, []string{"7 characters", "a character"})
	for _, secret := range []string{"hunter2", "§"} {
		if strings.Contains(all, secret) {
			t.Errorf("%q was logged:\n%s", secret, all)
		}
	}
}

func TestDescribeKey(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]string{
		"a": "a character", "+": "a character", "Shift+A": "a character",
		"Enter": "Enter", "Control+A": "Control+A", "Control++": "Control++",
	} {
		if got := describeKey(key); got != want {
			t.Errorf("%s: %s", key, got)
		}
	}
}

func TestFormatState(t *testing.T) {
	t.Parallel()
	got := formatState(browser.State{
		URL: "http://a/", Title: "x\nURL: fake", Loading: true, HumanControl: true,
		Tabs: []browser.TabInfo{{ID: "t1", URL: "http://a/", Title: "x", Active: true}, {ID: "t2", URL: "http://b/"}},
		Downloads: []browser.Download{
			{Name: "old", State: "completed"}, {Name: "z", Recent: true}, {Name: "a", State: "inProgress", Received: 1500, Total: 2e6},
			{Name: "b", State: "completed", Received: 10, Recent: true}, {Name: "c", State: "canceled", Error: "too large", Recent: true},
		},
	})
	want := `URL: http://a/
Title: "x\nURL: fake"
Still loading.
A human is controlling this session; actions are refused until they finish.
Tabs:
- t1 (active) "x" http://a/
- t2 "" http://b/
1 more downloads, see downloads.
Download "a": in progress, 1.5 kB of 2.0 MB
Download "b": completed, 10 B
Download "c": failed, too large`
	if got != want {
		t.Errorf("got:\n%s", got)
	}
}
