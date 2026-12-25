package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/denysvitali/browser-mcp/internal/browser"
)

// hashWait is how long a downloads call waits for checksums before returning
// without the unfinished ones.
const hashWait = 5 * time.Second

func (s *server) serveDownload(w http.ResponseWriter, r *http.Request) {
	sess, err := s.opt.Manager.Get(clientFrom(r.Context()).owner, r.PathValue("session"))
	if err != nil {
		http.Error(w, "No such download.", http.StatusNotFound)
		return
	}
	f, d, err := sess.OpenDownload(r.PathValue("download"))
	if err != nil {
		http.Error(w, "No such download, or it has not completed.", http.StatusNotFound)
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.Name}))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("ETag", `"`+d.ID+`"`) // completed files never change; lets clients resume with If-Range
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (s *server) describeDownloads(ctx context.Context, sess *browser.Session) string {
	list := sess.Downloads()
	if len(list) == 0 {
		return "No downloads."
	}
	sums := make([]*hash, len(list))
	for i, d := range list {
		if d.State == "completed" && d.Error == "" {
			sums[i] = s.hashes.start(sess, d.ID)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, hashWait)
	defer cancel()
	base := clientFrom(ctx).baseURL
	var b strings.Builder
	for i, d := range list {
		fmt.Fprintln(&b, downloadLine(d))
		if sums[i] == nil {
			continue
		}
		fmt.Fprintf(&b, "  id: %s\n  size: %d bytes\n  sha256: %s\n  url: %s\n", d.ID, d.Received, sums[i].wait(ctx),
			base.JoinPath("downloads", sess.ID, d.ID, url.PathEscape(d.Name)))
	}
	b.WriteString("URLs work only for you (the same client) and until the session closes.")
	return b.String()
}

// hashes caches checksums of completed downloads until their session ends.
type hashes struct {
	mu sync.Mutex
	m  map[*browser.Session]map[string]*hash
}

type hash struct {
	done chan struct{}
	text string // valid once done is closed
}

func (h *hash) wait(ctx context.Context) string {
	select {
	case <-h.done:
		return h.text
	default:
	}
	select {
	case <-h.done:
		return h.text
	case <-ctx.Done():
		return "still being computed, call downloads again"
	}
}

func (c *hashes) start(s *browser.Session, id string) *hash {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[*browser.Session]map[string]*hash{}
	}
	if c.m[s] == nil {
		c.m[s] = map[string]*hash{}
		go func() {
			<-s.Done()
			c.mu.Lock()
			delete(c.m, s)
			c.mu.Unlock()
		}()
	}
	if h := c.m[s][id]; h != nil {
		return h
	}
	h := &hash{done: make(chan struct{})}
	c.m[s][id] = h
	go func() {
		defer close(h.done)
		sum, err := sumDownload(s, id)
		if err != nil {
			h.text = "unavailable: " + err.Error()
			return
		}
		h.text = sum
	}()
	return h
}

func sumDownload(s *browser.Session, id string) (string, error) {
	f, _, err := s.OpenDownload(id)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
