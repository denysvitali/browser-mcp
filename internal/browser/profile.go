package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
)

// A profile is a client's named set of cookies on disk. A session that uses one
// starts with its cookies and replaces them when it closes. Only one session at
// a time may use a profile, or the last to close would undo the others' logins.
//
// Owners must be authenticated names: whoever gets an owner's name gets its
// logins, so an IP address, which can pass to someone else, is not enough.

const (
	maxProfiles = 50 // per owner
	profileExt  = ".json"
)

var (
	profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,49}$`)

	errProfileName = errors.New("profile names are up to 50 lowercase letters, digits, - and _")
	errNoProfiles  = errors.New("saved profiles are not enabled on this server")
)

// ownerDir hashes the owner, who may contain anything.
func (m *Manager) ownerDir(owner string) string {
	sum := sha256.Sum256([]byte(owner))
	return filepath.Join(m.opt.ProfilesDir, hex.EncodeToString(sum[:]))
}

func (m *Manager) profilePath(owner, name string) (string, error) {
	if m.opt.ProfilesDir == "" {
		return "", errNoProfiles
	}
	if !profileName.MatchString(name) {
		return "", errProfileName
	}
	return filepath.Join(m.ownerDir(owner), name+profileExt), nil
}

// Profiles lists the owner's saved profiles by name.
func (m *Manager) Profiles(owner string) ([]string, error) {
	if m.opt.ProfilesDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(m.ownerDir(owner))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), profileExt); ok && profileName.MatchString(name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// DeleteProfile removes a saved profile that no session is using.
func (m *Manager) DeleteProfile(owner, name string) error {
	path, err := m.profilePath(owner, name)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id := m.inUse[path]; id != "" {
		return errProfileInUse(name, id)
	}
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no saved profile %q", name)
	} else if err != nil {
		return err
	}
	return nil
}

func errProfileInUse(name, id string) error {
	return fmt.Errorf("profile %q is in use by session %s: use that session, or close it first", name, id)
}

// claimProfile reserves a profile for a session until releaseProfile. m.mu must
// be held.
func (m *Manager) claimProfile(owner, name, id string) (path string, err error) {
	if path, err = m.profilePath(owner, name); err != nil {
		return "", err
	}
	if other := m.inUse[path]; other != "" {
		return "", errProfileInUse(name, other)
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		saved, err := m.Profiles(owner)
		if err != nil {
			return "", err
		}
		if len(saved) >= maxProfiles {
			return "", fmt.Errorf("there are already %d saved profiles: delete one first", len(saved))
		}
	}
	m.inUse[path] = id
	return path, nil
}

func (m *Manager) releaseProfile(path string) {
	if path != "" {
		m.mu.Lock()
		delete(m.inUse, path)
		m.mu.Unlock()
	}
}

// loadProfile gives the new session the cookies of its profile.
func (s *Session) loadProfile(ctx context.Context) error {
	if s.profilePath == "" {
		return nil
	}
	raw, err := os.ReadFile(s.profilePath)
	if errors.Is(err, os.ErrNotExist) {
		s.profileLoaded.Store(true)
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading profile %q: %w", s.Profile, err)
	}
	var saved []*network.Cookie
	if err := jsonv2.Unmarshal(raw, &saved); err != nil {
		return fmt.Errorf("profile %q is damaged, delete it to start over: %w", s.Profile, err)
	}
	var cookies []*network.CookieParam
	for _, c := range saved {
		if p := cookieParam(c); p != nil {
			cookies = append(cookies, p)
		}
	}
	set := func(cookies ...*network.CookieParam) error {
		return second(cdp.Call(ctx, s.proc.conn.Root(), storage.SetCookies, storage.SetCookiesParams{Cookies: cookies, BrowserContextID: s.contextID}))
	}
	s.Restored = len(cookies)
	if err := set(cookies...); err != nil {
		// Chromium rejects all of them because of one, for instance after an
		// update made its rules stricter.
		s.Restored = 0
		for _, c := range cookies {
			if set(c) == nil {
				s.Restored++
			}
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		s.mgr.log.Warn("some cookies of a profile were not restored", "session", s.ID, "lost", len(cookies)-s.Restored, "err", err)
	}
	s.profileLoaded.Store(true)
	return nil
}

// cookieParam converts a cookie for setting it, or returns nil if it expired
// or cannot be set.
func cookieParam(c *network.Cookie) *network.CookieParam {
	p := &network.CookieParam{
		Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path, Secure: c.Secure, HTTPOnly: c.HTTPOnly, SameSite: c.SameSite,
		Priority: c.Priority, SourceScheme: c.SourceScheme, SourcePort: c.SourcePort, PartitionKey: c.PartitionKey,
	}
	if !c.Session {
		if c.Expires < float64(time.Now().Unix()) {
			return nil
		}
		p.Expires = cdp.TimeSinceEpoch(c.Expires)
	}
	if c.PartitionKeyOpaque {
		return nil
	}
	return p
}

// saveProfile replaces the profile with the session's cookies. A session whose
// own start failed must not, as it would erase the logins it never received.
func (s *Session) saveProfile(ctx context.Context) error {
	if !s.profileLoaded.Load() {
		return nil
	}
	r, err := cdp.Call(ctx, s.proc.conn.Root(), storage.GetCookies, storage.GetCookiesParams{BrowserContextID: s.contextID})
	if err != nil {
		return err
	}
	raw, err := jsonv2.Marshal(r.Cookies)
	if err != nil {
		return err
	}
	return writeFile(s.profilePath, raw)
}

// writeFile replaces a private file completely or not at all.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails once renamed
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
