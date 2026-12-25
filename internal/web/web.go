// Package web is the human UI: it shows every session live and lets a person
// take one over or kill it. It has no authentication; a proxy in front must
// provide that. It does defend against other websites open in the same browser.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/denysvitali/browser-mcp/internal/browser"
)

//go:embed static
var static embed.FS

// Websocket close codes the page understands.
const (
	closeEnded = 4001 // the session is over
	closeBusy  = 4002 // someone else is in control
)

const (
	writeTimeout  = 10 * time.Second
	pingInterval  = 15 * time.Second
	thumbInterval = time.Second
	maxInput      = 1 << 20 // bytes per message; pasted text is the largest
)

type server struct {
	m   *browser.Manager
	log *slog.Logger
}

// Handler serves the UI from the root path.
func Handler(m *browser.Manager, log *slog.Logger) http.Handler {
	s := &server{m, log}
	files, err := fs.Sub(static, "static")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(files))
	mux.HandleFunc("GET /api/sessions", s.list)
	mux.HandleFunc("GET /api/sessions/{id}/log", s.session(s.actions))
	mux.HandleFunc("GET /api/sessions/{id}/frames", s.session(s.frames))
	mux.HandleFunc("GET /api/sessions/{id}/control", s.session(s.control))
	mux.HandleFunc("POST /api/sessions/{id}/kill", s.session(s.kill))
	mux.HandleFunc("POST /api/sessions/{id}/dialog", s.session(s.dialog))
	mux.HandleFunc("POST /api/sessions/{id}/tabs/{tab}/activate", s.session(s.activateTab))
	mux.HandleFunc("POST /api/sessions/{id}/tabs/{tab}/close", s.session(s.closeTab))
	return secure(http.NewCrossOriginProtection().Handler(mux))
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type sessionInfo struct {
	ID          string            `json:"id"`
	Owner       string            `json:"owner"`
	Name        string            `json:"name"`
	Created     time.Time         `json:"created"`
	IdleSeconds int               `json:"idle_seconds"`
	State       browser.State     `json:"state"`
	LastAction  *browser.LogEntry `json:"last_action,omitempty"`
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	all := s.m.All()
	infos := make([]sessionInfo, len(all))
	var wg sync.WaitGroup
	for i, b := range all {
		wg.Go(func() {
			infos[i] = sessionInfo{
				ID: b.ID, Owner: b.Owner, Name: b.Name, Created: b.CreatedAt,
				IdleSeconds: int(b.Idle().Seconds()), State: b.State(r.Context()),
			}
			if log := b.Log(); len(log) > 0 {
				infos[i].LastAction = &log[len(log)-1]
			}
		})
	}
	wg.Wait()
	// The server's clock lets the page show ages correctly when its own is off.
	writeJSON(w, map[string]any{"now": time.Now(), "sessions": infos})
}

// session resolves the {id} in the path.
func (s *server) session(fn func(http.ResponseWriter, *http.Request, *browser.Session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := s.m.Lookup(r.PathValue("id"))
		if err != nil {
			http.Error(w, "This session has ended.", http.StatusNotFound)
			return
		}
		fn(w, r, b)
	}
}

func (s *server) actions(w http.ResponseWriter, _ *http.Request, b *browser.Session) {
	log := b.Log()
	if log == nil {
		log = []browser.LogEntry{}
	}
	writeJSON(w, log)
}

func (s *server) kill(w http.ResponseWriter, _ *http.Request, b *browser.Session) {
	s.log.Info("session killed from the web UI", "session", b.ID)
	b.Close()
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) activateTab(w http.ResponseWriter, r *http.Request, b *browser.Session) {
	finish(w, b.SwitchTab(r.PathValue("tab")))
}

func (s *server) closeTab(w http.ResponseWriter, r *http.Request, b *browser.Session) {
	ctx, cancel := context.WithTimeout(r.Context(), writeTimeout)
	defer cancel()
	finish(w, b.CloseTab(ctx, r.PathValue("tab")))
}

func (s *server) dialog(w http.ResponseWriter, r *http.Request, b *browser.Session) {
	var answer struct {
		Accept bool   `json:"accept"`
		Text   string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxInput)).Decode(&answer); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	finish(w, b.HumanDialog(r.Context(), answer.Accept, answer.Text))
}

func finish(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// frames streams the live view: each JPEG is a binary message, preceded by a
// JSON message with the viewport size whenever that changes. ?thumb slows the
// stream down for the overview.
func (s *server) frames(w http.ResponseWriter, r *http.Request, b *browser.Session) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has replied
	}
	defer c.CloseNow()
	ctx, cancel := context.WithCancel(c.CloseRead(r.Context()))
	defer cancel()
	go keepAlive(ctx, cancel, c)
	thumb := r.URL.Query().Has("thumb")
	var width, height int
	for f := range b.Watch(ctx) {
		if f.Width != width || f.Height != height {
			width, height = f.Width, f.Height
			if write(ctx, func(ctx context.Context) error {
				return wsjson.Write(ctx, c, map[string]int{"width": width, "height": height})
			}) != nil {
				return
			}
		}
		if write(ctx, func(ctx context.Context) error { return c.Write(ctx, websocket.MessageBinary, f.JPEG) }) != nil {
			return
		}
		if thumb {
			select {
			case <-time.After(thumbInterval):
			case <-ctx.Done():
				return
			}
		}
	}
	c.Close(closeEnded, "This session has ended.")
}

func write(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return fn(ctx)
}

// keepAlive cancels when the peer vanished without closing the connection,
// for example a phone that lost its network.
func keepAlive(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn) {
	defer cancel()
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if write(ctx, c.Ping) != nil {
				return
			}
		}
	}
}

// control hands the session to the human for as long as the websocket is open.
// The page may send input once it received the first message.
func (s *server) control(w http.ResponseWriter, r *http.Request, b *browser.Session) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(maxInput)
	release, err := b.TakeControl()
	if err != nil {
		c.Close(closeBusy, "Someone else is already in control.")
		return
	}
	defer release()
	s.log.Info("human took control", "session", b.ID)
	defer s.log.Info("human gave control back", "session", b.ID)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Reading separately from dispatching notices a closed window even while a
	// stuck page holds up an event.
	inputs := make(chan browser.HumanInput, 256)
	go func() {
		defer cancel()
		for {
			var in browser.HumanInput
			if wsjson.Read(ctx, c, &in) != nil {
				return
			}
			select {
			case inputs <- in:
			default: // the page is stuck; more input would not help it
			}
		}
	}()
	go keepAlive(ctx, cancel, c)
	if write(ctx, func(ctx context.Context) error { return wsjson.Write(ctx, c, map[string]bool{"control": true}) }) != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.Done():
			c.Close(closeEnded, "This session has ended.")
			return
		case in := <-inputs:
			if err := b.Input(ctx, in); err != nil && ctx.Err() == nil && !errors.Is(err, browser.ErrDialogOpen) {
				s.log.Debug("input failed", "session", b.ID, "type", in.Type, "err", err)
			}
		}
	}
}
