package browser

import "context"

// Point locates an element by snapshot ref, or a viewport position in CSS
// pixels when Ref is empty.
type Point struct {
	Ref  string
	X, Y float64
}

// Click presses a button ("left", "right" or "middle") count times.
func (t *Tab) Click(ctx context.Context, at Point, button string, count int) error { return errTODO }

// Drag moves from one point to another with the left button held.
func (t *Tab) Drag(ctx context.Context, from, to Point) error { return errTODO }

// Type enters text into an element, or the focused one when ref is empty.
// clear replaces the existing value; submit presses Enter afterwards.
func (t *Tab) Type(ctx context.Context, ref, text string, clear, submit bool) error { return errTODO }

// PressKey presses a key or combination such as "Enter" or "Control+A".
func (t *Tab) PressKey(ctx context.Context, combo string) error { return errTODO }

// SelectOption chooses options of a <select> by value or label.
func (t *Tab) SelectOption(ctx context.Context, ref string, values []string) error { return errTODO }

// Scroll scrolls by CSS pixels, over an element when ref is set.
func (t *Tab) Scroll(ctx context.Context, ref string, dx, dy float64) error { return errTODO }

// ScreenshotOptions selects what to capture; the default is the viewport.
type ScreenshotOptions struct {
	Ref      string
	FullPage bool
}

// Screenshot returns an image and its MIME type. Its pixels are CSS pixels, so
// viewport screenshots can be used to pick click coordinates.
func (t *Tab) Screenshot(ctx context.Context, opt ScreenshotOptions) (data []byte, mime string, err error) {
	return nil, "", errTODO
}

// Evaluate runs JavaScript in the top frame and returns the result as JSON.
func (t *Tab) Evaluate(ctx context.Context, script string) (string, error) { return "", errTODO }

// WaitOptions lists conditions; all that are set must hold.
type WaitOptions struct {
	Text     string // visible in any frame
	TextGone string
	URL      string // substring of the current URL
	Download bool   // no download in progress and at least one finished
}

// WaitFor polls until the conditions hold or ctx ends.
func (t *Tab) WaitFor(ctx context.Context, opt WaitOptions) error { return errTODO }
