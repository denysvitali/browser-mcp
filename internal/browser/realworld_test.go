package browser

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
)

// Each case reduces something that tripped up an agent on a real website.
func TestSnapshotRealWorldMarkup(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, html, want string }{
		{"blocks do not run together", `<div><div>One</div><div>Two</div></div>`, "- One\n- Two\n"},
		{"inline markup adds no spaces", `<p>un<b>believ</b>able, <i>yes</i>.</p>`, "- unbelievable, yes.\n"},
		{"code keeps its lines", "<pre>func main() {\n    <b>fmt</b>.Println(<i>1</i>)\n}</pre>", "- func main() {\n      fmt.Println(1)\n  }\n"},
		{"text areas keep their lines", "<textarea aria-label=Code>a\nb</textarea>", "- textbox \"Code\" [e] value=\"a\\nb\"\n"},
		{"text areas keep indentation", "<textarea aria-label=Code>if x:\n    y()</textarea>", "- textbox \"Code\" [e] value=\"if x:\\n    y()\"\n"},
		{"icons in controls", `<div role=tree><div role=treeitem tabindex=0 aria-label=src><span style="cursor:pointer;display:inline-block;width:9px;height:9px"></span></div></div>`, "- tree\n  - treeitem \"src\" [e]\n"},
		{"heading in link", `<a href="/x"><h2>Title</h2></a>`, "- link \"Title\" [e] heading url=/x\n"},
		{"link in heading", `<h2><a href="/x">Title</a></h2>`, "- link \"Title\" [e] heading url=/x\n"},
		{"layout tables", `<table><tr><td>a<td><a href="/x">b</a></table>`, "- a\n- link \"b\" [e] url=/x\n"},
		{"cursor marks clickables", `<div><div style="cursor:pointer">Open</div><div>Plain</div></div>`, "- clickable [e]: Open\n- Plain\n"},
		{"draggables", `<ul style="padding:9px"><li draggable=true>A<li draggable=true>B</ul>`, "- list\n  - listitem [e]: A\n  - listitem [e]: B\n"},
		{"empty handles", `<div style="cursor:grab;width:20px;height:20px" tabindex=0></div>`, "- draggable [e]\n"},
		{"sort order", `<table border=1><thead><tr><th aria-sort=descending>Age<th>Name</table>`, "- table [e]\n  - row\n    - columnheader sorted=descending: Age\n    - columnheader: Name\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := normalize(snap(t, open(t, c.html), SnapshotOptions{})); got != c.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}
}

func TestFilterKeepsContext(t *testing.T) {
	t.Parallel()
	s := open(t, `<table border=1><tr><th>Peak<th>Height<tr><td><a href=#>Olympus</a><td>21.9 km<tr><td>Everest<td>8.8 km</table>
<h2>Chapter 5</h2><p>It was a dreary night.</p><h2>Chapter 6</h2><p>Other.</p>`)
	if got := snap(t, s, SnapshotOptions{Filter: "olympus"}); !strings.Contains(got, "21.9 km") || strings.Contains(got, "Everest") {
		t.Errorf("row:\n%s", got)
	}
	if got := snap(t, s, SnapshotOptions{Filter: "chapter 5"}); !strings.Contains(got, "dreary night") || strings.Contains(got, "Other") {
		t.Errorf("heading:\n%s", got)
	}
}

func TestClickThroughOwnPseudoElement(t *testing.T) {
	t.Parallel()
	s := open(t, `<style>button{position:relative;width:80px;height:40px}button::after{content:"x";position:absolute;inset:0}</style>
<button aria-label=Delete onclick="document.title='clicked'"></button>`)
	ref := refOf(t, snap(t, s, SnapshotOptions{}), "Delete")
	if err := s.Do(t.Context(), "click", "", func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{Ref: ref}, "left", 1) }); err != nil {
		t.Fatal(err)
	}
	if got := s.State(t.Context()).Title; got != "clicked" {
		t.Errorf("title %q", got)
	}
}

// Code editors such as Monaco keep their text outside the focused element.
func TestClearInCodeEditor(t *testing.T) {
	t.Parallel()
	s := open(t, `<div id=out>old</div><textarea aria-label=Editor></textarea><script>
const area = document.querySelector("textarea"); let all = false
area.onkeydown = (e) => { if (e.ctrlKey && e.key === "a") { all = true; e.preventDefault() } }
area.oninput = () => { out.textContent = (all ? "" : out.textContent) + area.value; all = false; area.value = "" }</script>`)
	ref := refOf(t, snap(t, s, SnapshotOptions{}), "Editor")
	long := strings.Repeat("n", maxKeyedText+1)
	if err := s.Do(t.Context(), "type", "", func(ctx context.Context, tab *Tab) error { return tab.Type(ctx, ref, long, true, false) }); err != nil {
		t.Fatal(err)
	}
	if got := snap(t, s, SnapshotOptions{}); strings.Contains(got, "old") || !strings.Contains(got, long) {
		t.Errorf("not replaced:\n%s", got)
	}
}

func TestCrashedPageIsReported(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/": "<title>alive</title>hello"})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	start := time.Now()
	err := s.Do(t.Context(), "x", "", func(ctx context.Context, tab *Tab) error {
		return second(cdp.Call(ctx, tab.cdp, page.Crash, cdp.Empty{}))
	})
	if !errors.Is(err, ErrCrashed) || time.Since(start) > 10*time.Second {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	if err := s.Observe(t.Context(), "snapshot", "", func(context.Context, *Tab) error { return nil }); !errors.Is(err, ErrCrashed) {
		t.Fatalf("later action: %v", err)
	}
	if err := s.Do(t.Context(), "history", "reload", func(ctx context.Context, tab *Tab) error { return tab.Reload(ctx) }); err != nil {
		t.Fatal(err)
	}
	if got := snap(t, s, SnapshotOptions{}); !strings.Contains(got, "hello") {
		t.Errorf("after reload: %s", got)
	}
}

func TestUpload(t *testing.T) {
	t.Parallel()
	s := open(t, `<input type=file aria-label=Field multiple><button onclick="picker.click()">Attach</button>
<input type=file id=picker style="display:none"><button>Idle</button><pre id=out></pre><script>
for (const i of document.querySelectorAll("input")) i.onchange = async () => {
	out.textContent = ""; for (const f of i.files) out.textContent += f.name + "=" + await f.text() + ";" }</script>`)
	page := snap(t, s, SnapshotOptions{})
	upload := func(name string, files ...File) error {
		return try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Upload(ctx, refOf(t, page, name), files) })
	}
	a, b := File{Name: "../a.txt", Data: []byte("one")}, File{Name: "b.txt", Data: []byte("two")}
	if err := upload("Field", a, b); err != nil {
		t.Fatal(err)
	}
	if got := snap(t, s, SnapshotOptions{}); !strings.Contains(got, "a.txt=one;b.txt=two;") {
		t.Errorf("file field:\n%s", got)
	}
	if err := upload("Attach", b); err != nil {
		t.Fatal(err)
	}
	if got := snap(t, s, SnapshotOptions{}); !strings.Contains(got, "b.txt=two;") || strings.Contains(got, "a.txt=one") {
		t.Errorf("button:\n%s", got)
	}
	if err := upload("Attach", a, b); err == nil {
		t.Error("two files went into a single-file chooser")
	}
	if err := upload("Idle", a); err == nil || !strings.Contains(err.Error(), "no file chooser") {
		t.Errorf("button without chooser: %v", err)
	}
	err := try(t, s, func(ctx context.Context, tab *Tab) error {
		return tab.Click(ctx, Point{Ref: refOf(t, page, "Field")}, "left", 1)
	})
	if err == nil || !strings.Contains(err.Error(), "upload_file") {
		t.Errorf("clicking a file field: %v", err)
	}
}

func TestHover(t *testing.T) {
	t.Parallel()
	s := open(t, `<style>.sub{display:none}li:hover .sub{display:block}</style><ul><li><button>Menu</button><div class=sub>Secret</div></ul>`)
	ref := refOf(t, snap(t, s, SnapshotOptions{}), "Menu")
	if err := try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Hover(ctx, Point{Ref: ref}) }); err != nil {
		t.Fatal(err)
	}
	if got := snap(t, s, SnapshotOptions{}); !strings.Contains(got, "Secret") {
		t.Errorf("menu did not open:\n%s", got)
	}
}

func TestClickHiddenCheckboxThroughLabel(t *testing.T) {
	t.Parallel()
	s := open(t, `<input type=checkbox id=c style="position:absolute;width:0;height:0;appearance:none" onchange="document.title=this.checked"><label for=c>Cheap</label>`)
	ref := refOf(t, snap(t, s, SnapshotOptions{}), "Cheap")
	if err := try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{Ref: ref}, "left", 1) }); err != nil {
		t.Fatal(err)
	}
	if got := s.State(t.Context()).Title; got != "true" {
		t.Errorf("title %q", got)
	}
}

func TestTypingNowhereFails(t *testing.T) {
	t.Parallel()
	s := open(t, `<a href="#">Link</a>`)
	ref := refOf(t, snap(t, s, SnapshotOptions{}), "Link")
	for _, ref := range []string{"", ref} {
		if err := try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Type(ctx, ref, "x", false, false) }); err == nil {
			t.Errorf("typing into %q succeeded", ref)
		}
	}
}

func TestErrorPagesAreReported(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/": "<title>fine</title>"})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL+"/missing")
	if st := s.State(t.Context()); st.Status != 404 {
		t.Errorf("status %d", st.Status)
	}
	navigate(t, s, srv.URL)
	if st := s.State(t.Context()); st.Status != 0 || st.Title != "fine" {
		t.Errorf("state %+v", st)
	}
	dead := "http://127.0.0.1:1/"
	if err := try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Navigate(ctx, dead) }); err == nil {
		t.Error("no error for a dead server")
	}
	if st := s.State(t.Context()); st.URL != dead || st.Loading {
		t.Errorf("after a failed load: %+v", st)
	}
}

func TestWaitForDownloadIgnoresEarlierOnes(t *testing.T) {
	t.Parallel()
	s := open(t, `<a href="data:application/octet-stream,x" download=x.bin>Get</a>`)
	ref := refOf(t, snap(t, s, SnapshotOptions{}), "Get")
	if err := try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{Ref: ref}, "left", 1) }); err != nil {
		t.Fatal(err)
	}
	wait := func(d time.Duration) error {
		return s.Observe(t.Context(), "wait_for", "", func(ctx context.Context, tab *Tab) error {
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			return tab.WaitFor(ctx, WaitOptions{Download: true})
		})
	}
	if err := wait(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := try(t, s, func(context.Context, *Tab) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if wait(time.Second) == nil {
		t.Error("an old download satisfied the wait")
	}
}

func TestPermissionsAreDeniedAtOnce(t *testing.T) {
	t.Parallel()
	s := open(t, `<script>navigator.geolocation.getCurrentPosition(() => {}, (e) => document.title = "denied " + e.code)</script>`)
	eventually(t, "denial", func() bool { return s.State(t.Context()).Title == "denied 1" })
}

func TestPresentationalIframe(t *testing.T) {
	t.Parallel()
	s := open(t, `<iframe role=presentation srcdoc="<input type=checkbox aria-label=Robot>"></iframe>`)
	eventually(t, "iframe content", func() bool { return strings.Contains(snap(t, s, SnapshotOptions{}), `checkbox "Robot" [e`) })
}

func TestCoveringIframeIsNamed(t *testing.T) {
	t.Parallel()
	s := open(t, `<button>Buy</button><iframe title=Consent srcdoc="Cookies?" style="position:fixed;inset:0;width:100%;height:100%"></iframe>`)
	out := snap(t, s, SnapshotOptions{})
	buy, iframe := refOf(t, out, "Buy"), refOf(t, out, "Consent")
	err := s.Do(t.Context(), "click", "", func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{Ref: buy}, "left", 1) })
	if err == nil || !strings.Contains(err.Error(), "covered by <iframe") || !strings.Contains(err.Error(), "["+iframe+"]") {
		t.Errorf("error %v, want it to name %s", err, iframe)
	}
}
