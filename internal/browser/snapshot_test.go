package browser

import (
	"context"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// do runs fn on the active tab and fails the test on error.
func do(t *testing.T, s *Session, fn func(context.Context, *Tab) error) {
	t.Helper()
	if err := try(t, s, fn); err != nil {
		t.Fatal(err)
	}
}

func try(t *testing.T, s *Session, fn func(context.Context, *Tab) error) error {
	t.Helper()
	return s.Do(t.Context(), "test", "", fn)
}

func snap(t *testing.T, s *Session, opt SnapshotOptions) (out string) {
	t.Helper()
	do(t, s, func(ctx context.Context, tab *Tab) (err error) {
		out, err = tab.Snapshot(ctx, opt)
		return err
	})
	return out
}

// refOf returns the ref on the snapshot line that contains text.
func refOf(t *testing.T, snapshot, text string) string {
	t.Helper()
	for line := range strings.Lines(snapshot) {
		if m := regexp.MustCompile(`\[(e\d+)\]`).FindStringSubmatch(line); m != nil && strings.Contains(line, text) {
			return m[1]
		}
	}
	t.Fatalf("no ref for %q in:\n%s", text, snapshot)
	return ""
}

func evalJSON(t *testing.T, s *Session, js string) (out string) {
	t.Helper()
	do(t, s, func(ctx context.Context, tab *Tab) (err error) {
		out, err = tab.Evaluate(ctx, js)
		return err
	})
	return out
}

func open(t *testing.T, html string) *Session {
	t.Helper()
	srv := serve(t, map[string]string{"/": html})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	return s
}

func otherSite(srv *httptest.Server) string {
	return strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
}

func normalize(s string) string { return regexp.MustCompile(`\[e\d+\]`).ReplaceAllString(s, "[e]") }

func TestSnapshotOutline(t *testing.T) {
	t.Parallel()
	s := open(t, `<title>T</title><style>.cover{position:absolute}</style>
<h1>Hello <b>big</b> world</h1>
<p>See <a href="/docs?x=1">the docs</a> now</p><p>Second</p>
<div onclick="1">Click <i>me</i></div>
<form><label>Name <input value="Ann" required></label>
<label for=pw>Password</label><input id=pw type=password value=secret>
<label><input type=checkbox checked disabled> Agree</label>
<label for=gone>Fancy</label><input id=gone type=checkbox style="display:none">
<select aria-label=Size><option>Small<option selected>Large</select>
<input type=range aria-label=Volume value=30><input type=date aria-label=Day value=2025-01-31>
<input placeholder="Search here"></form>
<div contenteditable aria-label=Editor>rich <b>text</b></div>
<table><tr><th>City<th>Temp<tr><td>Rome<td><tr><td>Oslo<td><a href="https://example.com/">3</a></table>
<ul><li>one<li><a href="#">two</a></ul>
<button aria-expanded=false>Menu<img alt=Menu src=x></button><img alt=Logo src=x>
<details><summary>More</summary>hidden</details>
<div style="display:none">invisible</div><span aria-hidden=true>&#xe001;</span>`)
	want := `- heading "Hello big world" level=1
- See [the docs][e] now
- Second
- clickable [e]: Click me
- form
  - textbox "Name" [e] required value="Ann"
  - textbox "Password" [e] value="•••"
  - checkbox "Agree" [e] checked disabled
  - label "Fancy" [e]
  - combobox "Size" [e] collapsed value="Large" options=(Small | Large)
  - slider "Volume" [e] value="30" range=0..100
  - date "Day" [e] value="2025-01-31"
  - textbox "Search here" [e]
- textbox "Editor" [e]: rich text
- table [e]
  - row: City | Temp
  - row: Rome |
  - row: Oslo | [3][e]
- list
  - listitem: one
  - link "two" [e] url=#
- button "Menu Menu" [e] collapsed
- image "Logo" [e]
- button "More" [e] collapsed
`
	if got := normalize(snap(t, s, SnapshotOptions{})); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestSnapshotFilterAndCap(t *testing.T) {
	t.Parallel()
	s := open(t, `<nav aria-label=Top><ul><li><a href=/a>Alpha</a><li><a href=/b>Beta</a></ul></nav><main id=m></main>
<script>for (let i = 0; i < 600; i++) { const b = document.createElement("button"); b.textContent = "Button number " + i + " x".repeat(50); m.append(b) }</script>`)
	if got, want := normalize(snap(t, s, SnapshotOptions{Filter: "BETA"})), "- navigation \"Top\"\n  - list\n    - link \"Beta\" [e] url=/b\n"; got != want {
		t.Errorf("got:\n%s", got)
	}
	if got := snap(t, s, SnapshotOptions{Filter: "nowhere"}); !strings.Contains(got, "Nothing on the page matches") {
		t.Errorf("got %q", got)
	}
	link := refOf(t, snap(t, s, SnapshotOptions{Filter: "Alpha"}), "Alpha")
	if got := snap(t, s, SnapshotOptions{Ref: link}); !strings.HasPrefix(got, "- link \"Alpha\" ["+link+"] url=http://") {
		t.Errorf("subtree does not show the full URL: %q", got)
	}
	// The parts together hold every button exactly once.
	var all strings.Builder
	part := 1
	for ; ; part++ {
		got := snap(t, s, SnapshotOptions{Part: part})
		if len(got) > maxSnapshot+500 {
			t.Fatalf("part %d has %d characters", part, len(got))
		}
		all.WriteString(got)
		if strings.Contains(got, "the last.]") {
			break
		}
	}
	if part < 2 {
		t.Error("expected several parts")
	}
	for i := range 600 {
		if n := strings.Count(all.String(), fmt.Sprintf("Button number %d x", i)); n != 1 {
			t.Fatalf("button %d appears %d times", i, n)
		}
	}
	err := s.Observe(t.Context(), "snapshot", "", func(ctx context.Context, tab *Tab) error {
		_, err := tab.Snapshot(ctx, SnapshotOptions{Part: part + 1})
		return err
	})
	if err == nil {
		t.Error("a part past the end is not an error")
	}
}

func TestShortURL(t *testing.T) {
	long := strings.Repeat("x", 100)
	for _, c := range [][3]string{
		{"https://a.com/b?c=1", "https://a.com/", "/b?c=1"},
		{"https://a.com/b#top", "https://a.com/b#old", "#top"},
		{"https://b.com/", "https://a.com/", "https://b.com/"},
		{"https://a.com/dp/1?" + long, "https://a.com/s?k=1", "/dp/1?…"},
		{"https://a.com.evil.com/b", "https://a.com/", "https://a.com.evil.com/b"},
	} {
		if got := shortURL(c[0], c[1]); got != c[2] {
			t.Errorf("shortURL(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestRefsAreStable(t *testing.T) {
	t.Parallel()
	s := open(t, `<button id=a>One</button><button id=b>Two</button>`)
	first := snap(t, s, SnapshotOptions{})
	one, two := refOf(t, first, "One"), refOf(t, first, "Two")
	evalJSON(t, s, `document.body.prepend(Object.assign(document.createElement("button"), {textContent: "Zero"})); a.textContent = "Uno"; b.remove()`)
	second := snap(t, s, SnapshotOptions{})
	if refOf(t, second, "Uno") != one || refOf(t, second, "Zero") == two {
		t.Errorf("refs moved:\n%s\n%s", first, second)
	}
	click := func(ref string) error {
		return try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{Ref: ref}, "left", 1) })
	}
	for _, ref := range []string{two, "e999", "nonsense"} {
		if err := click(ref); err == nil || !strings.Contains(err.Error(), "new snapshot") {
			t.Errorf("%s: %v", ref, err)
		}
	}
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Reload(ctx) })
	if err := click(one); err == nil || !strings.Contains(err.Error(), "new snapshot") {
		t.Errorf("after reload: %v", err)
	}
	if third := snap(t, s, SnapshotOptions{}); refOf(t, third, "One") == one {
		t.Error("a new document reused a ref")
	}
}

// framesPage nests, from the outside in: page > other site > page's site, each
// scrolled, offset and with borders, plus an iframe in the page's own process.
func framesPage(t *testing.T) *Session {
	t.Helper()
	button := func(name string) string {
		return `<div style="height:700px">` + name + ` text</div><button onclick="this.textContent='` + name + ` clicked'">` + name + `</button><input aria-label="` + name + ` field"><div style="height:900px"></div>`
	}
	pages := map[string]string{"/inner": button("Inner"), "/same": button("Same")}
	srv := serve(t, pages)
	pages["/middle"] = button("Middle") + `<iframe src="` + srv.URL + `/inner" style="margin:40px;border:9px solid;padding:6px;height:300px"></iframe>`
	pages["/"] = `<div style="height:1500px"></div><iframe title=same src="/same" style="margin-left:30px;border:4px solid;padding:3px"></iframe>
<iframe title=other src="` + otherSite(srv) + `/middle" style="border:11px solid;padding:7px;width:500px;height:400px;transform:scale(.8)"></iframe><div style="height:2000px"></div>`
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	eventually(t, "frames", func() bool {
		out := snap(t, s, SnapshotOptions{})
		return strings.Contains(out, `"Inner"`) && strings.Contains(out, `"Same"`)
	})
	return s
}

func TestIframes(t *testing.T) {
	t.Parallel()
	s := framesPage(t)
	out := snap(t, s, SnapshotOptions{})
	if !regexp.MustCompile(`(?m)^- iframe "other" .*\n(  - .*\n)*  - iframe .*\n    - Inner text\n    - button "Inner"`).MatchString(out) {
		t.Fatalf("not nested:\n%s", out)
	}
	for _, name := range []string{"Same", "Middle", "Inner"} {
		do(t, s, func(ctx context.Context, tab *Tab) error {
			return tab.Click(ctx, Point{Ref: refOf(t, out, `button "`+name)}, "left", 1)
		})
		do(t, s, func(ctx context.Context, tab *Tab) error {
			return tab.Type(ctx, refOf(t, out, name+` field`), "héllo "+name, true, false)
		})
		now := snap(t, s, SnapshotOptions{})
		if !strings.Contains(now, name+" clicked") || !strings.Contains(now, `value="héllo `+name) {
			t.Errorf("%s:\n%s", name, now)
		}
		do(t, s, func(ctx context.Context, tab *Tab) error {
			if ok, err := tab.ContainsText(ctx, name+"  CLICKED"); err != nil || !ok {
				t.Errorf("%s: text not found, %v", name, err)
			}
			return nil
		})
	}
	do(t, s, func(ctx context.Context, tab *Tab) error {
		data, mime, err := tab.Screenshot(ctx, ScreenshotOptions{Ref: refOf(t, out, `button "Inner`)})
		if w, h := size(t, data); err == nil && (mime != "image/png" || w < 30 || w > 120 || h < 10 || h > 30) {
			t.Errorf("screenshot in nested iframe: %s %dx%d", mime, w, h)
		}
		return err
	})
}

func TestCoveredAndHungIframes(t *testing.T) {
	t.Parallel()
	pages := map[string]string{"/ok": `<button>Deep</button>`, "/hang": `<p>x</p><script>setTimeout(() => { for (;;); }, 300)</script>`}
	srv := serve(t, pages)
	pages["/"] = `<iframe src="` + otherSite(srv) + `/ok"></iframe><div id=veil style="position:fixed;inset:0">Veil</div>`
	pages["/2"] = `<button>Alive</button><iframe src="` + otherSite(srv) + `/hang"></iframe>`
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	var out string
	eventually(t, "iframe", func() bool { out = snap(t, s, SnapshotOptions{}); return strings.Contains(out, "Deep") })
	wantErr(t, click(t, s, refOf(t, out, "Deep")), `iframe is covered by <div id="veil">`)

	navigate(t, s, srv.URL+"/2")
	time.Sleep(time.Second)
	start := time.Now()
	out = snap(t, s, SnapshotOptions{})
	if d := time.Since(start); !strings.Contains(out, "Alive") || d > 3*frameTimeout {
		t.Errorf("after %s:\n%s", d, out)
	}
	if err := click(t, s, refOf(t, out, "Alive")); err != nil {
		t.Error(err)
	}
}

func TestContainsText(t *testing.T) {
	t.Parallel()
	s := open(t, `<p>Order <b>complete</b></p><div style="display:none">secret</div><script>/*scripted*/</script><div id=h></div>
<script>h.attachShadow({mode:"open"}).innerHTML = "<style>.x{}</style><p>In the shadow</p>"</script>`)
	do(t, s, func(ctx context.Context, tab *Tab) error {
		for text, want := range map[string]bool{"order complete": true, "in the shadow": true, "secret": false, "scripted": false, ".x{}": false} {
			if got, err := tab.ContainsText(ctx, text); err != nil || got != want {
				t.Errorf("%q: %t, %v", text, got, err)
			}
		}
		return nil
	})
}
