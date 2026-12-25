package browser

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"testing"
	"time"
)

// colors are easy to tell apart after JPEG compression.
var colorPages = map[string]string{
	"/red":   `<body style="background:red">`,
	"/green": `<body style="background:lime">`,
	"/blue":  `<body style="background:blue">`,
}

// waitColor reads frames until one's centre has the wanted dominant channel.
func waitColor(t *testing.T, frames <-chan Frame, want string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("stream ended while waiting for %s", want)
			}
			if f.Width != 1280 || f.Height != 800 {
				t.Fatalf("viewport %dx%d", f.Width, f.Height)
			}
			img, err := jpeg.Decode(bytes.NewReader(f.JPEG))
			if err != nil {
				t.Fatal(err)
			}
			if centre(img) == want {
				return
			}
		case <-timeout:
			t.Fatalf("no %s frame", want)
		}
	}
}

func centre(img image.Image) string {
	r, g, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
	const high, low = 0xc000, 0x4000
	switch {
	case r > high && g < low && b < low:
		return "red"
	case g > high && r < low && b < low:
		return "green"
	case b > high && r < low && g < low:
		return "blue"
	}
	return ""
}

func eval(t *testing.T, s *Session, script string) {
	t.Helper()
	if err := s.Do(t.Context(), "eval", "", func(ctx context.Context, tab *Tab) error { return evalGesture(ctx, tab, script) }); err != nil {
		t.Fatal(err)
	}
}

func TestWatchStreamsAndCleansUp(t *testing.T) {
	t.Parallel()
	srv := serve(t, colorPages)
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL+"/red")
	time.Sleep(300 * time.Millisecond) // let the page go quiet

	ctx, cancel := context.WithCancel(t.Context())
	first := s.Watch(ctx)
	waitColor(t, first, "red")
	second := s.Watch(t.Context())
	waitColor(t, second, "red")

	eval(t, s, `document.body.style.background = "blue"`)
	waitColor(t, first, "blue")
	waitColor(t, second, "blue")

	cancel()
	eventually(t, "closed channel", func() bool {
		select {
		case _, ok := <-first:
			return !ok
		default:
			return false
		}
	})
	eval(t, s, `document.body.style.background = "lime"`)
	waitColor(t, second, "green")

	s.mu.Lock()
	stopped := s.cast.stopped
	s.mu.Unlock()
	s.Close()
	eventually(t, "end of stream", func() bool {
		select {
		case _, ok := <-second:
			return !ok
		default:
			return false
		}
	})
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("screencast outlived the session")
	}
	if _, ok := <-s.Watch(t.Context()); ok {
		t.Fatal("closed session produced a frame")
	}
}

func TestWatchRestartsAfterLastWatcherLeaves(t *testing.T) {
	t.Parallel()
	srv := serve(t, colorPages)
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL+"/red")
	for i := range 6 {
		ctx, cancel := context.WithCancel(t.Context())
		waitColor(t, s.Watch(ctx), "red")
		time.Sleep(time.Duration(i%3) * frameInterval) // leave before and after the ack
		s.mu.Lock()
		stopped := s.cast.stopped
		s.mu.Unlock()
		cancel()
		if i < 3 {
			continue // the next watcher arrives while this run winds down
		}
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("screencast runs without watchers")
		}
	}
}

func TestWatchFollowsActiveTab(t *testing.T) {
	t.Parallel()
	srv := serve(t, colorPages)
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL+"/red")
	frames := s.Watch(t.Context())
	waitColor(t, frames, "red")
	eval(t, s, `window.open("/green", "_blank", "noopener"); 0`)
	waitColor(t, frames, "green")
	tabs := s.State(t.Context()).Tabs
	if err := s.SwitchTab(tabs[0].ID); err != nil {
		t.Fatal(err)
	}
	waitColor(t, frames, "red")
	if err := s.SwitchTab(tabs[1].ID); err != nil {
		t.Fatal(err)
	}
	waitColor(t, frames, "green")
	if err := s.CloseTab(t.Context(), tabs[1].ID); err != nil {
		t.Fatal(err)
	}
	waitColor(t, frames, "red")
}

func TestWatchDuringDialog(t *testing.T) {
	t.Parallel()
	srv := serve(t, colorPages)
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL+"/red")
	// A page that never painted before its dialog has no frame to show.
	eval(t, s, `requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(() => alert(1), 50))); 0`)
	eventually(t, "dialog", func() bool { return s.State(t.Context()).Dialog != nil })
	waitColor(t, s.Watch(t.Context()), "red")
}

func TestHumanInput(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/": `<body style="margin:0;height:5000px">
		<input id=i style="position:fixed;left:0;top:0;width:200px;height:40px">
		<button style="position:fixed;left:0;top:100px;width:200px;height:40px" onclick="document.title = confirm('sure?') + ':' + i.value">x</button>
		<script>
			i.onkeydown = e => { if (e.key == "Enter") document.title = i.value }
			onscroll = () => { if (scrollY > 0) document.title = "scrolled" }
		</script>`})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	click := func(y float64) (err error) {
		return errors.Join(
			s.Input(t.Context(), HumanInput{Type: "mousedown", X: 50, Y: y, Button: "left", Clicks: 1}),
			s.Input(t.Context(), HumanInput{Type: "mouseup", X: 50, Y: y, Button: "left", Clicks: 1}),
		)
	}
	if err := click(20); !errors.Is(err, ErrNoControl) {
		t.Fatalf("without control: %v", err)
	}
	release, err := s.TakeControl()
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []HumanInput{{Type: "nope"}, {Type: "mousedown", Button: "x"}, {Type: "keydown"}} {
		if s.Input(t.Context(), in) == nil {
			t.Errorf("accepted %+v", in)
		}
	}
	title := func(want string) {
		t.Helper()
		eventually(t, "title "+want, func() bool { return s.State(t.Context()).Title == want })
	}
	send := func(events ...HumanInput) {
		t.Helper()
		for _, in := range events {
			if err := s.Input(t.Context(), in); err != nil {
				t.Fatalf("%+v: %v", in, err)
			}
		}
	}
	if err := click(20); err != nil {
		t.Fatal(err)
	}
	send(
		HumanInput{Type: "keydown", Key: "a", Code: "KeyA", KeyCode: 65}, HumanInput{Type: "keyup", Key: "a", Code: "KeyA", KeyCode: 65},
		HumanInput{Type: "text", Text: "bcé"},
		HumanInput{Type: "keydown", Key: "Backspace", Code: "Backspace", KeyCode: 8},
		HumanInput{Type: "keydown", Key: "Enter", Code: "Enter", KeyCode: 13},
	)
	title("abc")
	send(HumanInput{Type: "wheel", X: 300, Y: 300, DY: 200})
	title("scrolled")

	// The click opens a dialog, which must not block the input stream.
	start := time.Now()
	if err := click(120); err != nil && !errors.Is(err, ErrDialogOpen) {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("input hung for %s", d)
	}
	eventually(t, "dialog", func() bool { return s.State(t.Context()).Dialog != nil })
	if err := s.HandleDialog(t.Context(), true, ""); !errors.Is(err, ErrHumanControl) {
		t.Fatalf("agent answered during human control: %v", err)
	}
	if err := s.HumanDialog(t.Context(), true, ""); err != nil {
		t.Fatal(err)
	}
	title("true:abc")
	release()
	if err := click(20); !errors.Is(err, ErrNoControl) {
		t.Fatalf("after release: %v", err)
	}
}

func TestHumanKeys(t *testing.T) {
	t.Parallel()
	srv := serve(t, map[string]string{"/": `<input id=i autofocus><input id=j><script>
		i.onselect = () => document.title = "selected " + (i.selectionEnd - i.selectionStart)
		i.onkeydown = e => { if (e.key == "Enter") document.title = "entered " + i.value }
		j.onfocus = () => document.title = "tabbed"
	</script>`})
	s := newSession(t, newManager(t, nil))
	navigate(t, s, srv.URL)
	release, err := s.TakeControl()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	press := func(key, code string, keyCode, modifiers int64) {
		t.Helper()
		for _, typ := range []string{"keydown", "keyup"} {
			in := HumanInput{Type: typ, Key: key, Code: code, KeyCode: keyCode, Modifiers: modifiers}
			if err := s.Input(t.Context(), in); err != nil {
				t.Fatalf("%s %s: %v", typ, key, err)
			}
		}
	}
	title := func(want string) {
		t.Helper()
		eventually(t, "title "+want, func() bool { return s.State(t.Context()).Title == want })
	}
	press("a", "KeyA", 65, 0)
	press("b", "KeyB", 66, 0)
	press("x", "KeyX", 88, 0)
	press("Backspace", "Backspace", 8, 0)
	press("ArrowLeft", "ArrowLeft", 37, 0)
	press("c", "KeyC", 67, 0)
	press("Enter", "Enter", 13, 0)
	title("entered acb")
	press("a", "KeyA", 65, modCtrl)
	title("selected 3")
	press("Tab", "Tab", 9, 0)
	title("tabbed")

	// Browser shortcuts would lead to pages that CheckURL forbids.
	press("j", "KeyJ", 74, modCtrl)
	press("t", "KeyT", 84, modCtrl)
	time.Sleep(time.Second)
	if st := s.State(t.Context()); len(st.Tabs) != 1 || st.URL != srv.URL+"/" {
		t.Fatalf("a shortcut reached the browser: %+v", st)
	}
}
