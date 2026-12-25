package e2e

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// serve runs a fixture site on a loopback address. The server under test must
// share this network and allow 127.0.0.1/32 and ::1/128, but not 127.0.0.2.
func serve(t *testing.T, ip string, h http.Handler) *httptest.Server {
	t.Helper()
	l, err := net.Listen("tcp", ip+":0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func page(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<!doctype html>", body)
	}
}

// otherSite is the same server on another site, so its iframes are cross-origin.
func otherSite(srv *httptest.Server) string {
	return strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
}

func mustContain(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("want %q in:\n%s", want, got)
	}
}

func TestDownload(t *testing.T) {
	b := open(t)
	file := make([]byte, 3<<20)
	rand.NewChaCha8([32]byte{}).Read(file)
	mux := http.NewServeMux()
	mux.Handle("/", page(`<title>Files</title><a href="/file">Get the file</a>`))
	mux.HandleFunc("/file", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="report 1.bin"`)
		w.Write(file)
	})
	b.call("navigate", args{"url": serve(t, "127.0.0.1", mux).URL})
	b.click("link", "Get the file")
	b.call("wait_for", args{"download": true})
	list := b.call("downloads", nil)
	mustContain(t, list, `"report 1.bin"`)
	mustContain(t, list, fmt.Sprintf("%x", sha256.Sum256(file)))
	if !bytes.Equal(b.fetchDownload(), file) {
		t.Fatal("the downloaded file differs")
	}
}

func TestPopup(t *testing.T) {
	b := open(t)
	mux := http.NewServeMux()
	mux.Handle("/", page(`<title>Opener</title><button onclick="window.open('/popup', '', 'width=400,height=300')">Open</button>`))
	mux.Handle("/popup", page(`<title>Popup</title><button onclick="opener.document.title = 'Told'; window.close()">Confirm</button>`))
	b.call("navigate", args{"url": serve(t, "127.0.0.1", mux).URL})
	b.click("button", "Open")
	b.call("wait_for", args{"url": "/popup"})
	b.click("button", "Confirm")
	// The popup closed itself, so the opener is active again.
	mustContain(t, b.snapshot(), `Title: "Told"`)
}

func TestDialog(t *testing.T) {
	b := open(t)
	srv := serve(t, "127.0.0.1", page(`<title>Dialog</title>
		<button onclick="document.querySelector('p').textContent = 'Hello ' + prompt('Your name?')">Ask</button><p></p>`))
	b.call("navigate", args{"url": srv.URL})
	mustContain(t, b.click("button", "Ask"), "Your name?")
	if out, err := b.try("click", args{"x": 1, "y": 1}); err == nil {
		t.Fatalf("clicked through an open dialog: %s", out)
	}
	b.call("handle_dialog", args{"accept": true, "text": "Ada"})
	mustContain(t, b.snapshot(), "Hello Ada")
}

func TestCrossOriginIframe(t *testing.T) {
	b := open(t)
	mux := http.NewServeMux()
	srv := serve(t, "127.0.0.1", mux)
	mux.Handle("/", page(`<title>Outer</title><div style="height:1500px">Tall</div>
		<iframe src="`+otherSite(srv)+`/inner" style="margin:30px;border:7px solid"></iframe>`))
	mux.Handle("/inner", page(`<input aria-label="Code"><button onclick="this.textContent = 'Sent ' + document.querySelector('input').value">Send</button>`))
	b.call("navigate", args{"url": srv.URL})
	b.call("wait_for", args{"text": "Send"})
	b.call("type", args{"ref": b.ref("textbox", "Code"), "text": "x42"})
	b.click("button", "Send")
	mustContain(t, b.snapshot(), "Sent x42")
}

// Mimics common bot checks: only trusted events count, and the slider wants a
// real drag with intermediate moves.
func TestFakeCaptcha(t *testing.T) {
	b := open(t)
	mux := http.NewServeMux()
	srv := serve(t, "127.0.0.1", mux)
	mux.Handle("/", page(`<title>Check</title><p id="state">Locked</p>
		<iframe src="`+otherSite(srv)+`/checkbox"></iframe>
		<div id="track" hidden style="position:relative;width:300px;height:40px;background:#ddd">
			<div id="knob" role="slider" tabindex="0" aria-label="Slide to verify" aria-valuemin="0" aria-valuemax="100" aria-valuenow="0"
				style="position:absolute;left:0;width:40px;height:40px;background:blue"></div>
			<div id="goal" role="button" tabindex="0" aria-label="Goal" style="position:absolute;right:0;width:40px;height:40px;background:green"></div>
		</div>
		<script>
			const track = document.getElementById('track'), knob = document.getElementById('knob')
			addEventListener('message', e => {
				if (e.origin === '`+otherSite(srv)+`' && e.data === 'checked') track.hidden = false
			})
			let start = null, moves = 0
			knob.addEventListener('pointerdown', e => { if (e.isTrusted) { start = e.clientX; moves = 0 } })
			addEventListener('pointermove', e => {
				if (start === null || !e.isTrusted || e.buttons !== 1) return
				moves++
				knob.style.left = Math.min(260, Math.max(0, e.clientX - start)) + 'px'
			})
			addEventListener('pointerup', () => {
				if (start === null) return
				start = null
				const done = parseFloat(knob.style.left) > 250 && moves >= 3
				document.getElementById('state').textContent = done ? 'Unlocked' : 'Try again'
			})
		</script>`))
	mux.Handle("/checkbox", page(`<label><input type="checkbox" onclick="if (event.isTrusted) parent.postMessage('checked', '*')"> I am not a robot</label>`))
	b.call("navigate", args{"url": srv.URL})
	b.call("wait_for", args{"text": "I am not a robot"})
	b.click("checkbox", "not a robot")
	snap := b.snapshot()
	knob, ok1 := find(snap, "slider", "Slide to verify")
	goal, ok2 := find(snap, "button", "Goal")
	if !ok1 || !ok2 {
		t.Fatalf("the checkbox did not reveal the slider:\n%s", snap)
	}
	b.call("drag", args{"from_ref": knob.ref, "to_ref": goal.ref})
	mustContain(t, b.snapshot(), "Unlocked")
}

func TestStreamedResults(t *testing.T) {
	b := open(t)
	mux := http.NewServeMux()
	mux.Handle("/", page(`<title>Search</title><form><input type="search" aria-label="Query"></form><p id="busy"></p><ul></ul>
		<script>
			document.querySelector('form').onsubmit = async e => {
				e.preventDefault()
				document.getElementById('busy').textContent = 'Searching'
				const r = await fetch('/results?q=' + document.querySelector('input').value)
				const lines = r.body.pipeThrough(new TextDecoderStream()).getReader()
				for (let c; !(c = await lines.read()).done;)
					document.querySelector('ul').insertAdjacentHTML('beforeend', c.value)
				document.getElementById('busy').textContent = ''
			}
		</script>`))
	mux.HandleFunc("/results", func(w http.ResponseWriter, r *http.Request) {
		for i := range 4 {
			time.Sleep(400 * time.Millisecond)
			fmt.Fprintf(w, "<li>%s result %d</li>", r.FormValue("q"), i+1)
			w.(http.Flusher).Flush()
		}
	})
	b.call("navigate", args{"url": serve(t, "127.0.0.1", mux).URL})
	b.call("type", args{"ref": b.ref("searchbox", "Query"), "text": "kiwi", "submit": true})
	b.call("wait_for", args{"text": "kiwi result 4", "text_gone": "Searching"})
	mustContain(t, b.snapshot(), "kiwi result 1")
}

func TestSessionIsolation(t *testing.T) {
	first, second := open(t), open(t)
	srv := serve(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "user", Value: "ada", Path: "/"})
		}
		user := "nobody"
		if c, err := r.Cookie("user"); err == nil {
			user = c.Value
		}
		page(`<p>Hello `+user+`</p><p id="s"></p><script>
			document.getElementById('s').textContent = 'Stored ' + localStorage.getItem('k')
			localStorage.setItem('k', 'v')</script>`)(w, r)
	}))
	first.call("navigate", args{"url": srv.URL + "/login"})
	first.call("navigate", args{"url": srv.URL})
	second.call("navigate", args{"url": srv.URL})
	mine, theirs := first.snapshot(), second.snapshot()
	mustContain(t, mine, "Hello ada")
	mustContain(t, mine, "Stored v")
	mustContain(t, theirs, "Hello nobody")
	mustContain(t, theirs, "Stored null")
}

func TestPrivateNetworkIsBlocked(t *testing.T) {
	b := open(t)
	var hits atomic.Int32
	secret := serve(t, "127.0.0.2", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		page("Secret")(w, r)
	}))
	b.get(secret.URL) // reachable without the browser's filter
	if hits.Swap(0) != 1 {
		t.Fatal("the private server does not work")
	}

	mux := http.NewServeMux()
	mux.Handle("/", page(`<p id="p">Trying</p><iframe src="`+secret.URL+`/frame"></iframe>
		<script>fetch('`+secret.URL+`/fetch').then(r => r.text(), () => 'Fetch refused').then(s => { document.getElementById('p').textContent = s })</script>`))
	mux.Handle("/redirect", http.RedirectHandler(secret.URL, http.StatusFound))
	public := serve(t, "127.0.0.1", mux)
	b.call("navigate", args{"url": public.URL})
	b.call("wait_for", args{"text_gone": "Trying"})
	for _, url := range []string{secret.URL, public.URL + "/redirect"} {
		b.call("navigate", args{"url": url})
		mustContain(t, b.snapshot(), "loopback address") // the agent learns why
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests reached the private server", n)
	}
}

func TestUploadAndHover(t *testing.T) {
	b := open(t)
	b.call("navigate", args{"url": serve(t, "127.0.0.1", page(`<title>Upload</title>
		<div onmouseenter="document.querySelector('p').textContent = 'Menu open'" style="cursor:pointer">Menu</div><p></p>
		<input id="picker" type="file" style="display:none" onchange="this.files[0].text().then(s => document.title = this.files[0].name + '=' + s)">
		<button onclick="document.getElementById('picker').click()">Attach</button>`)).URL})
	snap := b.snapshot()
	var menu string
	for _, e := range elements(snap) {
		if e.role == "clickable" {
			menu = e.ref
		}
	}
	b.call("hover", args{"ref": menu})
	mustContain(t, b.snapshot(), "Menu open")
	b.call("upload_file", args{"ref": b.ref("button", "Attach"), "files": []args{{"name": "note.txt", "text": "hi"}}})
	b.call("wait_for", args{"text": "Attach"})
	mustContain(t, b.snapshot(), "note.txt=hi")
}

// Needs BROWSER_MCP_ENABLE_WEBGL, whose renderer is a separate library in the image.
func TestWebGL(t *testing.T) {
	b := open(t)
	b.call("navigate", args{"url": serve(t, "127.0.0.1", page(`<p></p><script>
		const gl = document.createElement('canvas').getContext('webgl')
		document.querySelector('p').textContent = gl ? 'WebGL works' : 'No WebGL'</script>`)).URL})
	mustContain(t, b.snapshot(), "WebGL works")
}
