package browser

import (
	"bytes"
	"context"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"testing"
	"time"
)

func size(t *testing.T, data []byte) (w, h int) {
	t.Helper()
	c, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return c.Width, c.Height
}

func click(t *testing.T, s *Session, ref string) error {
	t.Helper()
	return try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{Ref: ref}, "left", 1) })
}

func press(t *testing.T, s *Session, combo string) {
	t.Helper()
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.PressKey(ctx, combo) })
}

func wantErr(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Errorf("got error %v, want %q", err, text)
	}
}

func wantEval(t *testing.T, s *Session, js, want string) {
	t.Helper()
	if got := evalJSON(t, s, js); got != want {
		t.Errorf("%s = %s, want %s", js, got, want)
	}
}

func TestClick(t *testing.T) {
	t.Parallel()
	s := open(t, `<body style="margin:0"><div style="position:fixed;top:0;width:100%;height:60px;background:red">Sticky header</div>
<div style="height:1500px"></div><button id=far onclick="log.push('far')">Far</button><div style="height:1500px"></div>
<button ondblclick="log.push('dbl')" oncontextmenu="log.push('ctx')" onauxclick="log.push('aux'+event.button)"><span>Multi</span></button>
<div style="position:relative"><button>Covered</button><div id=cover style="position:absolute;inset:0;background:#eee">Cookie wall</div></div>
<label><input type=checkbox id=box style="opacity:0;position:absolute"><span style="position:relative;background:#fff;padding:9px">Custom</span></label>
<button disabled>Off</button><button style="width:0;height:0;padding:0;border:0;overflow:hidden">Flat</button><div id=host></div>
<script>const log = [];
host.attachShadow({mode:"closed"}).innerHTML = "<button>Shadow</button>";</script>
<script>host.addEventListener("click", () => log.push("shadow"))</script>`)
	out := snap(t, s, SnapshotOptions{})
	for _, name := range []string{"Far", "Shadow", `checkbox "Custom`} {
		if err := click(t, s, refOf(t, out, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	multi := Point{Ref: refOf(t, out, "Multi")}
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, multi, "left", 2) })
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, multi, "right", 1) })
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, multi, "middle", 1) })
	wantEval(t, s, `log.join()+box.checked`, `"far,shadow,dbl,ctx,aux2,aux1true"`)

	wantErr(t, click(t, s, refOf(t, out, "Covered")), `covered by <div id="cover"> "Cookie wall"`)
	wantErr(t, click(t, s, refOf(t, out, "Off")), "is disabled")
	wantErr(t, click(t, s, refOf(t, out, "Flat")), "not visible")
	wantErr(t, try(t, s, func(ctx context.Context, tab *Tab) error { return tab.Click(ctx, Point{X: 5000, Y: 5}, "left", 1) }), "outside")

	// A target under a sticky header is moved out from below it.
	evalJSON(t, s, `scrollTo(0, far.offsetTop - 10)`)
	if err := click(t, s, refOf(t, out, "Far")); err != nil {
		t.Error(err)
	}
	do(t, s, func(ctx context.Context, tab *Tab) error {
		tab.Evaluate(ctx, `scrollTo(0, far.offsetTop - 200)`)
		return tab.Click(ctx, Point{X: 10, Y: 205}, "left", 1)
	})
	wantEval(t, s, `log.filter(x => x == "far").length`, "3")
}

func TestType(t *testing.T) {
	t.Parallel()
	s := open(t, `<form onsubmit="log.push('submit'); return false"><input aria-label=Plain value=old></form>
<input type=email aria-label=Mail value="a@b"><input type=date aria-label=Day><textarea aria-label=Area></textarea>
<div contenteditable aria-label=Rich>one <b>two</b></div><input readonly aria-label=Fixed><button>Btn</button>
<script>const log = [], [plain, mail, day] = document.querySelectorAll("input"), area = document.querySelector("textarea"), rich = document.querySelector("[contenteditable]");
for (const e of ["keydown", "input", "change"]) plain.addEventListener(e, (ev) => log.push(ev.key || e))</script>`)
	out := snap(t, s, SnapshotOptions{})
	typ := func(name, text string, clear, submit bool) error {
		return try(t, s, func(ctx context.Context, tab *Tab) error {
			return tab.Type(ctx, refOf(t, out, name), text, clear, submit)
		})
	}
	steps := []struct {
		name, text string
		clear      bool
		js, want   string
	}{
		{"Plain", "er", false, "plain.value", `"older"`},
		{"Plain", "Hi, You!", true, "plain.value", `"Hi, You!"`},
		{"Plain", "日本 😀", true, "plain.value", `"日本 😀"`},
		{"Plain", "", true, "plain.value", `""`},
		{"Mail", ".org", false, "mail.value", `"a@b.org"`},
		{"Mail", "x@y.z", true, "mail.value", `"x@y.z"`},
		{"Day", "2025-02-03", false, "day.value", `"2025-02-03"`},
		{"Area", "a\nb", false, "area.value", `"a\nb"`},
		{"Area", strings.Repeat("long ", 50), true, "area.value.length", `250`},
		{"Rich", "!", false, "rich.innerText", `"one two!"`},
		{"Rich", "new", true, "rich.innerText", `"new"`},
		{"Rich", "", true, "rich.innerText.trim()", `""`},
	}
	for _, c := range steps {
		if err := typ(c.name, c.text, c.clear, false); err != nil {
			t.Errorf("%s %q: %v", c.name, c.text, err)
		}
		wantEval(t, s, c.js, c.want)
	}
	evalJSON(t, s, `log.length = 0`)
	if err := typ("Plain", "aB", true, true); err != nil {
		t.Error(err)
	}
	wantEval(t, s, `log.join()`, `"a,input,B,input,Enter,change,submit"`)
	wantErr(t, typ("Fixed", "x", false, false), "read-only")
	wantErr(t, typ("Btn", "x", false, false), "takes no text")
	wantErr(t, typ("Day", "tomorrow", false, false), "2025-01-31")

	do(t, s, func(ctx context.Context, tab *Tab) error {
		tab.Evaluate(ctx, `plain.focus()`)
		return tab.Type(ctx, "", "focused", true, false)
	})
	wantEval(t, s, `plain.value`, `"focused"`)
}

func TestPressKey(t *testing.T) {
	t.Parallel()
	s := open(t, `<input id=a value="some text"><input id=b><script>
let last; addEventListener("keydown", (e) => last = [e.key, e.code, e.keyCode, e.ctrlKey, e.shiftKey, e.altKey].join()); a.focus()</script>`)
	for combo, want := range map[string]string{
		"F5": "F5,F5,116,false,false,false", "ctrl+K": "k,KeyK,75,true,false,false", "Shift+a": "A,KeyA,65,false,true,false",
		"Control++": "+,Equal,187,true,false,false", "Alt+Shift+1": "!,Digit1,49,false,true,true", "Esc": "Escape,Escape,27,false,false,false",
	} {
		press(t, s, combo)
		wantEval(t, s, `last`, `"`+want+`"`)
	}
	evalJSON(t, s, `a.value = "some text"; a.focus()`)
	press(t, s, "Control+A")
	wantEval(t, s, `a.selectionEnd - a.selectionStart`, "9")
	press(t, s, "Control+C")
	press(t, s, "Tab")
	wantEval(t, s, `document.activeElement.id`, `"b"`)
	press(t, s, "Shift+Tab")
	wantEval(t, s, `document.activeElement.id`, `"a"`)
	press(t, s, "End")
	press(t, s, "Backspace")
	press(t, s, "Shift+ArrowLeft")
	press(t, s, "Delete")
	press(t, s, "y")
	wantEval(t, s, `a.value`, `"some tey"`)
	press(t, s, "Control+z")
	wantEval(t, s, `a.value != "some tey"`, `true`)
	press(t, s, "Control+J") // a browser shortcut
	press(t, s, "Control+W")
	if st := s.State(t.Context()); len(st.Tabs) != 1 {
		t.Errorf("a browser shortcut ran: %+v", st.Tabs)
	}
	for _, bad := range []string{"", "Hyper+A", "a+b", "F99"} {
		if err := try(t, s, func(ctx context.Context, tab *Tab) error { return tab.PressKey(ctx, bad) }); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestSelectOption(t *testing.T) {
	t.Parallel()
	s := open(t, `<select aria-label=One><option value=s>Small<option value=l>Large size<option disabled>None</select>
<select multiple aria-label=Many><option>A<option selected>B<option>C</select><button>Btn</button>
<script>const log = [], [one, many] = document.querySelectorAll("select"); for (const e of ["input", "change"]) one.addEventListener(e, () => log.push(e + one.value))</script>`)
	out := snap(t, s, SnapshotOptions{})
	sel := func(name string, values ...string) error {
		return try(t, s, func(ctx context.Context, tab *Tab) error { return tab.SelectOption(ctx, refOf(t, out, name), values) })
	}
	for _, v := range []string{"l", "small", "Large size"} {
		if err := sel("One", v); err != nil {
			t.Error(err)
		}
	}
	if err := sel("Many", "A", "C"); err != nil {
		t.Error(err)
	}
	wantEval(t, s, `log.join() + [...many.selectedOptions].map(o => o.value)`, `"inputl,changel,inputs,changes,inputl,changelA,C"`)
	wantErr(t, sel("One", "Huge"), `Options: "Small" (value "s"), "Large size" (value "l")`)
	wantErr(t, sel("One", "None"), "disabled")
	wantErr(t, sel("Btn", "x"), "not a native dropdown")
	wantErr(t, click(t, s, refOf(t, out, "One")), "native dropdown")
}

const dragPage = `<div id=track style="width:300px;height:20px;background:#ccc"><div id=thumb role=slider aria-label=Thumb tabindex=0 style="width:20px;height:20px;background:red;position:relative"></div></div>
<div id=src draggable=true role=button tabindex=0 style="width:80px;height:40px">Card</div><div id=dst role=button tabindex=0 style="width:80px;height:80px">Bin</div>
<script>const log = []; let held;
thumb.onpointerdown = (e) => { held = true; thumb.setPointerCapture(e.pointerId) };
thumb.onpointermove = (e) => { if (held) { thumb.style.left = e.clientX - track.offsetLeft - 10 + "px"; thumb.dataset.moves = +(thumb.dataset.moves || 0) + 1 } };
thumb.onpointerup = () => held = false;
src.ondragstart = (e) => { e.dataTransfer.setData("text/plain", "card"); log.push("start") };
src.ondragend = () => log.push("end");
dst.ondragenter = dst.ondragover = (e) => e.preventDefault();
dst.ondrop = (e) => { e.preventDefault(); log.push("drop " + e.dataTransfer.getData("text/plain")) }</script>`

func TestDrag(t *testing.T) {
	t.Parallel()
	s := open(t, dragPage)
	out := snap(t, s, SnapshotOptions{})
	do(t, s, func(ctx context.Context, tab *Tab) error {
		return tab.Drag(ctx, Point{Ref: refOf(t, out, "Thumb")}, Point{X: 218, Y: 18})
	})
	wantEval(t, s, `[thumb.style.left, held, thumb.dataset.moves > 5]`, `["200px",false,true]`)
	for range 2 {
		do(t, s, func(ctx context.Context, tab *Tab) error {
			return tab.Drag(ctx, Point{Ref: refOf(t, out, "Card")}, Point{Ref: refOf(t, out, "Bin")})
		})
	}
	wantEval(t, s, `log.join()`, `"start,drop card,end,start,drop card,end"`)
}

func TestDragInCrossSiteIframe(t *testing.T) {
	t.Parallel()
	pages := map[string]string{"/drag": dragPage + `<p id=out></p><script>src.addEventListener("dragend", () => out.textContent = "result: " + log)</script>`}
	srv := serve(t, pages)
	pages["/"] = `<iframe style="margin:50px;width:500px;height:400px" src="` + otherSite(srv) + `/drag"></iframe>`
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	var out string
	eventually(t, "iframe", func() bool { out = snap(t, s, SnapshotOptions{}); return strings.Contains(out, "Bin") })
	do(t, s, func(ctx context.Context, tab *Tab) error {
		return tab.Drag(ctx, Point{Ref: refOf(t, out, "Card")}, Point{Ref: refOf(t, out, "Bin")})
	})
	if out = snap(t, s, SnapshotOptions{}); !strings.Contains(out, "result: start,drop card,end") {
		t.Errorf("got:\n%s", out)
	}
}

func TestScroll(t *testing.T) {
	t.Parallel()
	s := open(t, `<div id=box role=region tabindex=0 aria-label=Box style="width:200px;height:200px;overflow:auto"><div style="height:2000px;width:900px">x</div></div><div style="height:5000px"></div>`)
	out := snap(t, s, SnapshotOptions{})
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Scroll(ctx, refOf(t, out, "Box"), 50, 300) })
	eventually(t, "box scroll", func() bool { return evalJSON(t, s, `[box.scrollLeft, box.scrollTop, scrollY]`) == `[50,300,0]` })
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Scroll(ctx, "", 0, 700) })
	eventually(t, "page scroll", func() bool { return evalJSON(t, s, `scrollY`) == "700" })
	do(t, s, func(ctx context.Context, tab *Tab) error { return tab.Scroll(ctx, "", 0, -700) })
	eventually(t, "page scroll", func() bool { return evalJSON(t, s, `scrollY`) == "0" })
}

func TestScreenshot(t *testing.T) {
	t.Parallel()
	s := open(t, `<body style="margin:0"><div style="height:2000px"></div><button style="display:block;width:120px;height:40px;border:0;padding:0;background:rgb(255,0,0)"></button>
<div role=img aria-label=Tall style="width:100px;height:3000px;background:blue"></div>`)
	out := snap(t, s, SnapshotOptions{})
	shoot := func(opt ScreenshotOptions, wantMIME string, wantW, wantH int) []byte {
		t.Helper()
		var data []byte
		do(t, s, func(ctx context.Context, tab *Tab) (err error) {
			var mime string
			data, mime, err = tab.Screenshot(ctx, opt)
			if err == nil && mime != wantMIME {
				t.Errorf("type %s, want %s", mime, wantMIME)
			}
			return err
		})
		if w, h := size(t, data); w != wantW || h != wantH {
			t.Errorf("%+v: %dx%d, want %dx%d", opt, w, h, wantW, wantH)
		}
		return data
	}
	shoot(ScreenshotOptions{}, "image/jpeg", 1280, 800)
	shoot(ScreenshotOptions{FullPage: true}, "image/jpeg", 1265, 5040)
	shoot(ScreenshotOptions{Ref: refOf(t, out, "Tall")}, "image/png", 100, 3000)
	img, _, err := image.Decode(bytes.NewReader(shoot(ScreenshotOptions{Ref: refOf(t, out, "button")}, "image/png", 120, 40)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []image.Point{{0, 0}, {119, 39}} {
		if r, g, _, _ := img.At(p.X, p.Y).RGBA(); r>>8 != 255 || g != 0 {
			t.Errorf("pixel %v is not the button", p)
		}
	}
	evalJSON(t, s, `document.body.style.height = "30000px"`)
	shoot(ScreenshotOptions{FullPage: true}, "image/jpeg", 1265, maxShotHeight)
}

func TestEvaluate(t *testing.T) {
	t.Parallel()
	s := open(t, `<title>é</title>`)
	for js, want := range map[string]string{
		`1 + 1`: "2", `({b: [1, "é"], a: null})`: `{"b":[1,"é"],"a":null}`, `undefined`: "null", `Promise.resolve(3)`: "3",
		`const x = 4; return x`: "4", `return await Promise.resolve(5)`: "5", `() => document.title`: `"é"`, `async () => 6;`: "6", `NaN`: `"NaN"`,
	} {
		wantEval(t, s, js, want)
	}
	for js, want := range map[string]string{`nope.x`: "nope is not defined", `throw 5`: "5", `Promise.reject(new Error("later"))`: "later", `(`: "SyntaxError"} {
		wantErr(t, try(t, s, func(ctx context.Context, tab *Tab) error { _, err := tab.Evaluate(ctx, js); return err }), want)
	}
}

func TestWaitFor(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{
		"/":     `<p>Loading</p><script>setTimeout(() => location.href = "/next", 400)</script>`,
		"/next": `<p id=p>Loading</p><script>setTimeout(() => p.textContent = "Ready", 400)</script>`,
	})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	wait := func(opt WaitOptions, d time.Duration) error {
		return s.Observe(t.Context(), "wait", "", func(ctx context.Context, tab *Tab) error {
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			return tab.WaitFor(ctx, opt)
		})
	}
	if err := wait(WaitOptions{Text: "ready", TextGone: "Loading", URL: "/next"}, 10*time.Second); err != nil {
		t.Error(err)
	}
	wantErr(t, wait(WaitOptions{Text: "Ready", TextGone: "ready"}, 2*time.Second), `"ready" to disappear`)
	wantErr(t, wait(WaitOptions{Download: true}, 400*time.Millisecond), "a download")
	wantErr(t, wait(WaitOptions{}, time.Second), "nothing to wait for")
}

func TestActionsRaisingDialogs(t *testing.T) {
	t.Parallel()
	s := open(t, `<button onclick="document.title = confirm('sure?')">Ask</button><button onmousedown="alert('down')" onmouseup="document.title='up'">Down</button>
<input aria-label=In onkeydown="alert('key')" onkeyup="document.title='keyup'">`)
	out := snap(t, s, SnapshotOptions{})
	steps := []struct {
		msg, title string
		act        func() error
	}{
		{"sure?", "true", func() error { return click(t, s, refOf(t, out, "Ask")) }},
		{"down", "up", func() error { return click(t, s, refOf(t, out, "Down")) }},
		{"sure?", "true", func() error { return click(t, s, refOf(t, out, "Ask")) }}, // no button is stuck
		{"key", "keyup", func() error {
			return try(t, s, func(ctx context.Context, tab *Tab) error {
				return tab.Type(ctx, refOf(t, out, "In"), "x", false, false)
			})
		}},
	}
	for _, c := range steps {
		start := time.Now()
		if err := c.act(); err != nil {
			t.Fatalf("%s: %v", c.msg, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: returned after %s", c.msg, d)
		}
		if d := s.State(t.Context()).Dialog; d == nil || d.Message != c.msg {
			t.Fatalf("%s: dialog %+v", c.msg, d)
		}
		if err := s.HandleDialog(t.Context(), true, ""); err != nil {
			t.Fatal(err)
		}
		eventually(t, c.title, func() bool { return s.State(t.Context()).Title == c.title })
	}
}

func TestClickOpensPopupAndClosesIt(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/": `<a href="/pop" target=_blank>Open</a>`, "/pop": `<button onclick="close()">Close</button>`})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	if err := click(t, s, refOf(t, snap(t, s, SnapshotOptions{}), "Open")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "popup", func() bool { return strings.HasSuffix(s.State(t.Context()).URL, "/pop") })
	var out string
	eventually(t, "popup content", func() bool { out = snap(t, s, SnapshotOptions{}); return strings.Contains(out, "Close") })
	if err := click(t, s, refOf(t, out, "Close")); err != nil {
		t.Fatal(err)
	}
}
