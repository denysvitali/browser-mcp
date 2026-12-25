package browser

import "context"

// Frame is one JPEG image of the active tab. Width and Height are the viewport
// size in CSS pixels, for mapping clicks back to the page.
type Frame struct {
	JPEG          []byte
	Width, Height int
}

// Watch streams the active tab, following tab switches, until ctx or the
// session ends; then the channel closes. Slow readers skip frames. Several
// watchers may share a session. A new watcher gets a frame at once even if the
// page is static.
func (s *Session) Watch(ctx context.Context) <-chan Frame { return nil }

// HumanInput is a raw input event from the UI. It is only accepted while
// control is taken.
type HumanInput struct {
	Type      string  `json:"type"` // mousedown, mouseup, mousemove, wheel, keydown, keyup, text
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	DX        float64 `json:"dx,omitempty"`
	DY        float64 `json:"dy,omitempty"`
	Button    string  `json:"button,omitempty"`
	Clicks    int64   `json:"clicks,omitempty"`
	Key       string  `json:"key,omitempty"`
	Code      string  `json:"code,omitempty"`
	KeyCode   int64   `json:"keyCode,omitempty"`
	Modifiers int64   `json:"modifiers,omitempty"` // CDP bits: Alt=1 Ctrl=2 Meta=4 Shift=8
	Text      string  `json:"text,omitempty"`
}

// Input forwards a human's input to the active tab.
func (s *Session) Input(ctx context.Context, in HumanInput) error { return errTODO }
