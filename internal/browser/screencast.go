package browser

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
)

const (
	frameInterval = 80 * time.Millisecond // at most 12.5 fps
	inputTimeout  = 5 * time.Second
)

// ErrNoControl refuses human input while the agent is in charge.
var ErrNoControl = errors.New("take control of the session first")

// Frame is one JPEG image of the active tab. Width and Height are the viewport
// size in CSS pixels, for mapping clicks back to the page.
type Frame struct {
	JPEG          []byte
	Width, Height int
}

// screencast is the live view shared by a session's watchers. Session.mu
// guards it.
type screencast struct {
	watchers map[chan Frame]bool // each buffers only the newest frame
	last     *Frame              // of the active tab
	stop     context.CancelFunc
	stopped  chan struct{} // closed once the last run has wound down
}

// Watch streams the active tab, following tab switches, until ctx or the
// session ends; then the channel closes. Slow readers skip frames. Several
// watchers may share a session. A new watcher gets a frame at once even if the
// page is static.
func (s *Session) Watch(ctx context.Context) <-chan Frame {
	out := make(chan Frame, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &s.cast
	if len(c.watchers) == 0 {
		run, cancel := context.WithCancel(context.Background())
		previous, stopped := c.stopped, make(chan struct{})
		*c = screencast{watchers: map[chan Frame]bool{}, stop: cancel, stopped: stopped}
		go func() {
			defer close(stopped)
			if previous != nil {
				<-previous // its stop command must not end our screencast
			}
			s.runCast(run)
		}()
	} else if c.last != nil {
		out <- *c.last
	}
	c.watchers[out] = true
	go func() {
		select {
		case <-ctx.Done():
		case <-s.done:
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.cast.watchers, out)
		close(out)
		if len(s.cast.watchers) == 0 {
			s.cast.stop()
		}
	}()
	return out
}

// runCast streams whichever tab is active until ctx ends.
func (s *Session) runCast(ctx context.Context) {
	for ctx.Err() == nil {
		var t *Tab
		err := s.waitFor(ctx, func() bool {
			t = s.active
			return t != nil && !t.gone()
		})
		if err != nil {
			return
		}
		s.castTab(ctx, t)
	}
}

func (t *Tab) gone() bool {
	select {
	case <-t.cdp.Done():
		return true
	default:
		return false
	}
}

// castTab streams t while it is the active tab.
func (s *Session) castTab(ctx context.Context, t *Tab) {
	frames := make(chan page.EventScreencastFrame, 8)
	defer t.cdp.Listen(func(method string, params jsonv2.Value) {
		var ev page.EventScreencastFrame
		if method != page.ScreencastFrame.Method || jsonv2.Unmarshal(params, &ev) != nil {
			return
		}
		select {
		case frames <- ev:
		default:
		}
	})()

	s.mu.Lock()
	s.cast.last = nil
	s.mu.Unlock()
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), inputTimeout)
		defer cancel()
		cdp.Call(stop, t.cdp, page.StopScreencast, cdp.Empty{})
	}()
	quality := int64(70)
	start, cancel := context.WithTimeout(ctx, actionTimeout)
	_, err := cdp.Call(start, t.cdp, page.StartScreencast, page.StartScreencastParams{
		Format: page.StartScreencastFormatJpeg, Quality: &quality,
		// Chromium holds back the newest frame until the last one is acked, so
		// delaying the ack limits the rate without losing the final image.
		MaxFramesInFlight: 1, SendLastFrame: on(),
	})
	cancel()
	if err != nil && ctx.Err() == nil && !t.gone() {
		s.mgr.log.Warn("screencast failed", "session", s.ID, "err", err)
	}

	for {
		s.mu.Lock()
		active, changed := s.active, s.changed
		s.mu.Unlock()
		if active != t {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.cdp.Done():
			return
		case <-changed:
		case ev := <-frames:
			if ev.Metadata != nil {
				s.publish(t, Frame{JPEG: ev.Data, Width: int(ev.Metadata.DeviceWidth), Height: int(ev.Metadata.DeviceHeight)})
			}
			select {
			case <-time.After(frameInterval):
			case <-ctx.Done():
				return
			}
			ack, cancel := context.WithTimeout(ctx, inputTimeout)
			cdp.Call(ack, t.cdp, page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: ev.SessionID})
			cancel()
		}
	}
}

func (s *Session) publish(t *Tab, f Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != t {
		return
	}
	s.cast.last = &f
	for w := range s.cast.watchers {
		select {
		case <-w: // replace a frame nobody has read yet
		default:
		}
		w <- f
	}
}

// HumanInput is a raw input event from the UI. It is only accepted while
// control is taken.
type HumanInput struct {
	Type      string  `json:"type"` // mousedown, mouseup, mousemove, wheel, keydown, keyup, text
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	DX        float64 `json:"dx,omitempty"`
	DY        float64 `json:"dy,omitempty"`
	Button    string  `json:"button,omitempty"` // for mousemove, the one held down
	Clicks    int64   `json:"clicks,omitempty"`
	Key       string  `json:"key,omitempty"`
	Code      string  `json:"code,omitempty"`
	KeyCode   int64   `json:"keyCode,omitempty"`
	Modifiers int64   `json:"modifiers,omitempty"` // CDP bits: Alt=1 Ctrl=2 Meta=4 Shift=8
	Text      string  `json:"text,omitempty"`
}

// Input forwards a human's input to the active tab.
func (s *Session) Input(ctx context.Context, in HumanInput) error {
	dispatch, err := in.command()
	if err != nil {
		return err
	}
	s.mu.Lock()
	human, t := s.human, s.active
	if human {
		s.lastUsed = time.Now()
	}
	s.mu.Unlock()
	if !human {
		return ErrNoControl
	}
	if t == nil {
		return errors.New("the session has no open tab")
	}
	ctx, cancelTimeout := context.WithTimeout(ctx, inputTimeout)
	defer cancelTimeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Chromium answers only after the page handled the event, which a dialog delays.
	stop, err := t.guard(false, func(why error) { cancel(why) })
	if err != nil {
		return err
	}
	defer stop()
	if err := dispatch(ctx, t.cdp); err != nil && context.Cause(ctx) != errInterrupted {
		return err
	}
	return nil
}

// wheelParams always sends both deltas: Chromium requires them, but cdproto
// omits zeros.
type wheelParams struct {
	input.DispatchMouseEventParams
	DeltaX float64 `json:"deltaX"`
	DeltaY float64 `json:"deltaY"`
}

var dispatchWheel = cdp.Command[wheelParams, cdp.Empty]{Method: input.CommandDispatchMouseEvent}

var mouseButtons = map[string]int64{"left": 1, "right": 2, "middle": 4}

// command validates the event and returns the CDP call that performs it.
func (in HumanInput) command() (func(context.Context, cdp.Session) error, error) {
	switch in.Type {
	case "mousedown", "mouseup", "mousemove", "wheel":
		held, ok := mouseButtons[in.Button]
		if !ok && (in.Button != "" || in.Type == "mousedown" || in.Type == "mouseup") {
			return nil, fmt.Errorf("unknown mouse button %q", in.Button)
		}
		p := input.DispatchMouseEventParams{
			X: in.X, Y: in.Y, Modifiers: in.Modifiers, Button: input.MouseButton(in.Button), Buttons: held,
		}
		switch in.Type {
		case "mousedown":
			p.Type, p.ClickCount = input.DispatchMouseEventTypeMousePressed, max(in.Clicks, 1)
		case "mouseup":
			p.Type, p.ClickCount, p.Buttons = input.DispatchMouseEventTypeMouseReleased, max(in.Clicks, 1), 0
		case "mousemove":
			p.Type = input.DispatchMouseEventTypeMouseMoved
		case "wheel":
			p.Type = input.DispatchMouseEventTypeMouseWheel
			return call(dispatchWheel, wheelParams{p, in.DX, in.DY}), nil
		}
		return call(input.DispatchMouseEvent, p), nil
	case "keydown", "keyup":
		if in.Key == "" {
			return nil, errors.New("key is missing")
		}
		// No native key code, for the reason given at Tab.keyDown.
		p := input.DispatchKeyEventParams{
			Type: input.DispatchKeyEventTypeKeyUp, Key: in.Key, Code: in.Code, Modifiers: in.Modifiers,
			WindowsVirtualKeyCode: in.KeyCode,
		}
		if in.Type == "keydown" {
			p.Type = input.DispatchKeyEventTypeRawKeyDown
			if text := in.typed(); text != "" {
				p.Type, p.Text, p.UnmodifiedText = input.DispatchKeyEventTypeKeyDown, text, text
			}
		}
		return call(input.DispatchKeyEvent, p), nil
	case "text":
		return call(input.InsertText, input.InsertTextParams{Text: in.Text}), nil
	}
	return nil, fmt.Errorf("unknown input type %q", in.Type)
}

// typed is the text a key press enters, if any.
func (in HumanInput) typed() string {
	switch {
	case in.Modifiers&^modShift != 0:
		return ""
	case in.Key == "Enter":
		return "\r"
	case utf8.RuneCountInString(in.Key) == 1:
		return in.Key
	}
	return ""
}

func call[P, R any](cmd cdp.Command[P, R], params P) func(context.Context, cdp.Session) error {
	return func(ctx context.Context, c cdp.Session) error {
		return second(cdp.Call(ctx, c, cmd, params))
	}
}
