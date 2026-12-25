package browser

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newProfileSession(t *testing.T, m *Manager, owner, profile string) *Session {
	t.Helper()
	s, err := m.Create(t.Context(), owner, "", profile)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProfileKeepsCookies(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	got := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/set":
			for _, c := range []string{
				"session=1; Path=/",
				"lasting=2; Path=/; Max-Age=3600; HttpOnly; SameSite=Strict",
				"__Host-strict=3; Path=/; Secure",
				"domain=4; Path=/; Domain=site.localhost",
				"parted=5; Path=/; Secure; SameSite=None; Partitioned",
				"brief=6; Path=/; Max-Age=1",
			} {
				w.Header().Add("Set-Cookie", c)
			}
		case "/favicon.ico":
			return
		}
		var names []string
		for _, c := range r.Cookies() {
			names = append(names, c.Name+"="+c.Value)
		}
		slices.Sort(names)
		mu.Lock()
		got[r.URL.Path] = names
		mu.Unlock()
		fmt.Fprint(w, "<title>ok</title>")
	}))
	defer srv.Close()
	url := strings.Replace(srv.URL, "127.0.0.1", "www.site.localhost", 1) // loopback, where Secure works without TLS
	check := func(path string, want ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(got[path], want) {
			t.Errorf("%s got %q, want %q", path, got[path], want)
		}
	}

	dir := t.TempDir()
	edit := func(o *Options) { o.ProfilesDir = dir }
	m := newManager(t, edit)
	a := newProfileSession(t, m, "alice", "news")
	navigate(t, a, url+"/set")
	time.Sleep(1100 * time.Millisecond) // until "brief" expires
	m.Close()                           // like a shutdown, which must save too

	files, _ := filepath.Glob(filepath.Join(dir, "*", "*"))
	if len(files) != 1 {
		t.Fatalf("files %q", files)
	}
	for path, mode := range map[string]os.FileMode{files[0]: 0o600, filepath.Dir(files[0]): 0o700} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v", path, st.Mode(), err)
		}
	}

	m = newManager(t, edit)
	a = newProfileSession(t, m, "alice", "news")
	if a.Restored != 5 {
		t.Errorf("restored %d cookies", a.Restored)
	}
	navigate(t, a, url+"/alice")
	check("/alice", "__Host-strict=3", "domain=4", "lasting=2", "parted=5", "session=1")
	for path, s := range map[string]*Session{"/bob": newProfileSession(t, m, "bob", "news"), "/other": newProfileSession(t, m, "alice", "other"), "/none": newProfileSession(t, m, "alice", "")} {
		navigate(t, s, url+path)
		check(path)
	}
}

func TestProfileIsKeptWhenNotLoaded(t *testing.T) {
	t.Parallel()
	m := newManager(t, func(o *Options) { o.ProfilesDir = t.TempDir() })
	path, err := m.profilePath("alice", "news")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(path, []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second also shows that the first released the profile
		if _, err := m.Create(t.Context(), "alice", "", "news"); err == nil || !strings.Contains(err.Error(), "damaged") {
			t.Fatalf("got %v", err)
		}
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "damaged" {
		t.Fatalf("overwritten with %q, %v", raw, err)
	}
	if err := m.DeleteProfile("alice", "news"); err != nil {
		t.Fatal(err)
	}

	// A crash also releases the profile and keeps the saved one.
	newProfileSession(t, m, "alice", "news").Close()
	before, _ := os.ReadFile(path)
	s := newProfileSession(t, m, "alice", "news")
	s.proc.kill()
	<-s.Done()
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("crash left %q, %v", after, err)
	}
	eventually(t, "profile usable after a crash", func() bool {
		_, err := m.Create(t.Context(), "alice", "", "news")
		return err == nil
	})
}

func TestProfileNamesAndLimit(t *testing.T) {
	t.Parallel()
	m := &Manager{opt: Options{ProfilesDir: t.TempDir()}, inUse: map[string]string{}}
	for _, name := range []string{"", "..", "../x", "a/b", "a.b", ".tmp", "Upper", "-x", strings.Repeat("a", 51)} {
		if _, err := m.claimProfile("alice", name, "s"); err != errProfileName {
			t.Errorf("%q: %v", name, err)
		}
	}
	for i := range maxProfiles {
		path, err := m.claimProfile("../alice", fmt.Sprintf("p%d", i), "s")
		if err != nil {
			t.Fatal(err)
		}
		if err := writeFile(path, []byte("[]")); err != nil {
			t.Fatal(err)
		}
		m.releaseProfile(path)
	}
	if _, err := m.claimProfile("../alice", "more", "s"); err == nil {
		t.Error("no limit")
	}
	if _, err := m.claimProfile("../alice", "p0", "s"); err != nil {
		t.Errorf("existing profile refused at the limit: %v", err)
	}
	if _, err := (&Manager{}).claimProfile("alice", "news", "s"); err != errNoProfiles {
		t.Errorf("disabled: %v", err)
	}
}

func TestProfilesDirIsChecked(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	file := filepath.Join(data, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(data, "browser-mcp"), filepath.Join(data, "browser-mcp", "profiles"), file} {
		if m, err := Start(t.Context(), Options{DataDir: data, ProfilesDir: dir}); err == nil || !strings.Contains(err.Error(), "profiles cannot be") {
			if m != nil {
				m.Close()
			}
			t.Errorf("%s: %v", dir, err)
		}
	}
}
