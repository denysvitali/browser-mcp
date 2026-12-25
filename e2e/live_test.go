package e2e

import (
	"archive/zip"
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// live runs one attempt at a real site. The outcome is passed, failed, or
// blocked (reported as a skip) when the site refuses automated visitors. That
// is the site's decision, so nothing here tries to get around it.
func live(t *testing.T, site string, visit func(*visitor) string) {
	if os.Getenv("E2E_LIVE") == "" {
		t.Skip("E2E_LIVE is not set")
	}
	v := &visitor{browser: open(t), prefix: filepath.Join(cmp.Or(os.Getenv("E2E_ARTIFACTS"), os.TempDir()), "live-"+site)}
	if err := os.MkdirAll(filepath.Dir(v.prefix), 0o755); err != nil {
		t.Fatal(err)
	}
	outcome, detail := "failed", "see the log"
	defer func() {
		if v.blocked != "" {
			outcome, detail = "blocked", v.blocked
		} else if v.note != "" && outcome == "failed" {
			detail = v.note
		}
		v.shot("end")
		if snap, err := v.try("snapshot", nil); err == nil {
			os.WriteFile(v.prefix+"-end.txt", []byte(snap), 0o644)
		}
		t.Logf("RESULT %s: %s: %s", site, outcome, detail)
		if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			fmt.Fprintf(f, "- **%s**: %s (%s)\n", site, outcome, detail)
		}
	}()
	detail = visit(v)
	outcome = "passed"
}

type visitor struct {
	*browser
	prefix  string
	shots   int
	blocked string
	note    string // likely reason, should the visit fail
	tried   bool   // the bot check's checkbox was clicked
}

func (v *visitor) shot(name string) {
	v.shots++
	v.screenshot(fmt.Sprintf("%s-%d-%s.png", v.prefix, v.shots, name))
}

var challenge = regexp.MustCompile(`(?i)just a moment|verify(ing)? (that )?you are (a )?human|slide right to secure|security verification|unusual traffic|not a robot|attention required|you have been blocked|access denied`)

// look returns a snapshot of the page behind any consent prompt, and ends the
// test as blocked at a bot challenge.
func (v *visitor) look() string {
	v.t.Helper()
	snap := v.snapshot()
	if what := challenge.FindString(snap); what != "" {
		v.shot("challenge")
		// The check may finish on its own, or show its checkbox late.
		for end := time.Now().Add(30 * time.Second); challenge.MatchString(snap) && time.Now().Before(end); {
			if box, ok := find(snap, "checkbox", "human|robot"); ok && !v.tried {
				v.tried = true
				v.call("click", args{"ref": box.ref})
			}
			time.Sleep(2 * time.Second)
			snap = v.snapshot()
		}
		if challenge.MatchString(snap) {
			v.blocked = fmt.Sprintf("bot challenge %q, checkbox tried: %t", what, v.tried)
			v.t.Skip("blocked: ", v.blocked)
		}
	}
	if e, ok := find(snap, "button", `^(reject all|decline( all)?|accept all|accept|agree|consent|do not consent|i agree|got it)$`); ok {
		v.t.Logf("answering the consent prompt with %q", e.name)
		v.call("click", args{"ref": e.ref})
		snap = v.snapshot()
	}
	return snap
}

// until looks at the page once a second until want is satisfied.
func (v *visitor) until(what string, want func(snap string) bool) string {
	v.t.Helper()
	var snap string
	for range 20 {
		if snap = v.look(); want(snap) {
			return snap
		}
		time.Sleep(time.Second)
	}
	v.t.Fatalf("%s did not appear in:\n%s", what, snap)
	return ""
}

func (v *visitor) untilElement(role, name string) element {
	v.t.Helper()
	var e element
	v.until(role+" "+name, func(snap string) (ok bool) {
		e, ok = find(snap, role, name)
		return ok
	})
	return e
}

func TestLiveAPKPure(t *testing.T) {
	live(t, "apkpure", func(v *visitor) string {
		v.call("navigate", args{"url": "https://apkpure.com/netflix-app/com.netflix.mediaclient"})
		v.shot("app")
		started := func() bool { return !strings.Contains(v.call("downloads", nil), "No downloads.") }
		// The first link may lead to a page with the real one.
		for range 2 {
			e := v.untilElement("link", `^download.*apk|^download$`)
			t.Logf("clicking %s", e.line)
			v.call("click", args{"ref": e.ref})
			for range 10 {
				if started() {
					break
				}
				time.Sleep(time.Second)
			}
			if started() {
				break
			}
			v.look()
			v.shot("next")
		}
		if !started() {
			t.Fatal("no download started")
		}
		for i := 0; ; i++ { // the file is large
			_, err := v.try("wait_for", args{"download": true, "timeout_seconds": 60})
			if err == nil {
				break
			}
			if i == 4 {
				t.Fatal(err)
			}
		}
		t.Log(v.call("downloads", nil))
		return checkAPK(t, v.fetchDownload())
	})
}

// checkAPK accepts an APK or an XAPK, a ZIP of split APKs with a manifest.
func checkAPK(t *testing.T, file []byte) string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatalf("not a ZIP: %v (starts with %q)", err, file[:min(len(file), 100)])
	}
	has := func(name string) bool {
		return slices.ContainsFunc(z.File, func(f *zip.File) bool { return f.Name == name })
	}
	switch {
	case has("AndroidManifest.xml"):
		return fmt.Sprintf("APK, %d bytes", len(file))
	case has("manifest.json") && slices.ContainsFunc(z.File, func(f *zip.File) bool { return strings.HasSuffix(f.Name, ".apk") }):
		return fmt.Sprintf("XAPK, %d bytes", len(file))
	}
	t.Fatalf("a ZIP of %d files, but not an APK or XAPK", len(z.File))
	return ""
}

// Google describes each result to screen readers like this: "From 97 US dollars.
// Nonstop flight with Alaska. Leaves San Francisco International Airport at ..."
var flight = regexp.MustCompile(`From ([\d,]+) US dollars.*?flight with ([^.]+)\.`)

func TestLiveGoogleFlights(t *testing.T) {
	live(t, "flights", func(v *visitor) string {
		v.call("navigate", args{"url": "https://www.google.com/travel/flights?hl=en&curr=USD"})
		v.shot("start")

		v.call("click", args{"ref": v.untilElement("combobox", "ticket type|round trip").ref})
		v.call("click", args{"ref": v.untilElement("option", "one way").ref})
		for _, place := range []struct{ field, text, option string }{
			{"where from", "San Francisco", "san francisco"},
			{"where to", "Seattle", "seattle"},
		} {
			v.call("click", args{"ref": v.untilElement("combobox", place.field).ref})
			// Clicking moves the focus to the input of an overlay.
			v.call("press_key", args{"key": "Control+A"})
			v.call("type", args{"text": place.text})
			v.call("click", args{"ref": v.untilElement("option", place.option).ref})
		}
		v.shot("places")

		v.call("click", args{"ref": v.untilElement("textbox", "departure").ref})
		v.call("type", args{"text": time.Now().AddDate(0, 1, 0).Format("Jan 2, 2006"), "submit": true})
		v.shot("date")
		v.call("click", args{"ref": v.untilElement("button", "^done").ref})
		v.shot("filled")
		if e, ok := find(v.look(), "button", "^search$"); ok { // some variants search on their own
			v.call("click", args{"ref": e.ref})
		}

		reloaded := false
		snap := v.until("a flight with airline and price", func(snap string) bool {
			if e, ok := find(snap, "button", "^reload$"); ok && !reloaded { // "Oops, something went wrong."
				reloaded = true
				v.note = "Google answered the search with an error instead of flights"
				v.shot("oops")
				v.call("click", args{"ref": e.ref})
			}
			return flight.MatchString(snap)
		})
		if !strings.Contains(snap, "Seattle") {
			t.Fatalf("results are not for Seattle:\n%s", snap)
		}
		all := flight.FindAllStringSubmatch(snap, -1)
		for _, f := range all {
			t.Logf("flight: %s, USD %s", f[2], f[1])
		}
		return fmt.Sprintf("%d flights, first: %s for USD %s", len(all), all[0][2], all[0][1])
	})
}

// The New York Times blocks headless browsers outright.
func TestLiveNYTimes(t *testing.T) {
	live(t, "nytimes", func(v *visitor) string {
		v.call("navigate", args{"url": "https://www.nytimes.com/"})
		v.shot("start")
		snap := v.until("the front page", func(snap string) bool {
			return strings.Contains(snap, `heading "New York Times - Top Stories"`)
		})
		stories := strings.Count(snap, "- article")
		if stories < 5 {
			t.Fatalf("only %d stories in:\n%s", stories, snap)
		}
		return fmt.Sprintf("front page with %d stories", stories)
	})
}
