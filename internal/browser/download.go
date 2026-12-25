package browser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/target"
)

// Download is a file the page sent. Files live until the session closes.
type Download struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	State    string `json:"state"` // inProgress, completed or canceled
	Received int64  `json:"received_bytes"`
	Total    int64  `json:"total_bytes,omitempty"`
	Error    string `json:"error,omitempty"`
	Recent   bool   `json:"-"` // it began with or after the latest action

	frame   cdp.FrameID
	started time.Time
}

// initDownloads uses a browser-level CDP session of its own, because each one
// can only configure downloads once. Chromium sends every context's download
// events to all of them, so ownDownloads filters by frame.
func (s *Session) initDownloads(ctx context.Context) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	r, err := cdp.Call(ctx, s.proc.conn.Root(), target.AttachToBrowserTarget, cdp.Empty{})
	if err != nil {
		return err
	}
	s.browser = s.proc.conn.Session(r.SessionID)
	s.browser.Listen(s.onDownloadEvent)
	on := true
	_, err = cdp.Call(ctx, s.browser, browser.SetDownloadBehavior, browser.SetDownloadBehaviorParams{
		Behavior:         browser.SetDownloadBehaviorBehaviorAllowAndName,
		BrowserContextID: s.contextID,
		DownloadPath:     s.dir,
		EventsEnabled:    &on,
	})
	return err
}

func (s *Session) onDownloadEvent(method string, params jsonv2.Value) {
	switch method {
	case browser.DownloadWillBegin.Method:
		var ev browser.EventDownloadWillBegin
		if jsonv2.Unmarshal(params, &ev) != nil {
			return
		}
		s.mu.Lock()
		s.downloads = append(s.downloads, &Download{
			ID: ev.GUID, URL: ev.URL, State: "inProgress", frame: ev.FrameID, started: time.Now(),
			Name: safeName(ev.SuggestedFilename),
		})
		s.notify()
		s.mu.Unlock()
	case browser.DownloadProgress.Method:
		var ev browser.EventDownloadProgress
		if jsonv2.Unmarshal(params, &ev) != nil {
			return
		}
		limit := s.mgr.opt.MaxDownloadBytes
		s.mu.Lock()
		tooBig := false
		for _, d := range s.ownDownloads() {
			if d.ID != ev.GUID {
				continue
			}
			d.State, d.Received, d.Total = string(ev.State), int64(ev.ReceivedBytes), int64(ev.TotalBytes)
			if limit > 0 && max(d.Received, d.Total) > limit && d.Error == "" {
				tooBig = true
				d.Error = fmt.Sprintf("larger than the %d byte limit", limit)
			}
		}
		s.notify()
		s.mu.Unlock()
		if tooBig {
			ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
			defer cancel()
			cdp.Call(ctx, s.browser, browser.CancelDownload, browser.CancelDownloadParams{GUID: ev.GUID, BrowserContextID: s.contextID})
			os.Remove(filepath.Join(s.dir, ev.GUID))
		}
	}
}

// Downloads lists the session's downloads, oldest first.
func (s *Session) Downloads() []Download {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Download
	for _, d := range s.ownDownloads() {
		c := *d
		c.Recent = !d.started.Before(s.lastDo)
		out = append(out, c)
	}
	return out
}

// ownDownloads drops other sessions' downloads. It filters on read rather than
// on arrival because a download event can overtake the event announcing its
// frame. s.mu must be held.
func (s *Session) ownDownloads() []*Download {
	var own []*Download
	for _, d := range s.downloads {
		if s.frames[d.frame] {
			own = append(own, d)
		}
	}
	return own
}

func (s *Session) addFrame(id cdp.FrameID) {
	s.mu.Lock()
	s.frames[id] = true
	s.mu.Unlock()
}

// OpenDownload opens a completed file.
func (s *Session) OpenDownload(id string) (*os.File, Download, error) {
	for _, d := range s.Downloads() {
		if d.ID != id {
			continue
		}
		if d.State != "completed" || d.Error != "" {
			return nil, d, fmt.Errorf("download is not available (state %s) %s", d.State, d.Error)
		}
		f, err := os.Open(filepath.Join(s.dir, d.ID))
		return f, d, err
	}
	return nil, Download{}, fmt.Errorf("no download %q", id)
}

// safeName reduces a name chosen by a page or an agent to a plain file name.
func safeName(name string) string {
	name = filepath.Base(filepath.Clean("/" + strings.ReplaceAll(name, `\`, "/")))
	if name == "/" {
		return ""
	}
	return name
}
