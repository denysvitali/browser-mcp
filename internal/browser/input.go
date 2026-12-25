package browser

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

const (
	maxKeyedText     = 100   // longer text is inserted at once instead of key by key
	maxShotHeight    = 10000 // CSS pixels
	maxShotWidth     = 4000
	maxPNGArea       = 300_000 // larger images become JPEG
	waitPollInterval = 250 * time.Millisecond
)

// Point locates an element by snapshot ref, or a viewport position in CSS
// pixels when Ref is empty.
type Point struct {
	Ref  string
	X, Y float64
}

// describeJS renders a node for error messages.
const describeJS = `function() {
	const e = this.nodeType === 1 ? this : this.parentElement || this.host;
	if (!e) return "another element";
	const cls = typeof e.className === "string" && e.className.trim() ? ' class="' + e.className.trim().slice(0, 60) + '"' : "";
	const text = (e.innerText || "").replace(/\s+/g, " ").trim().slice(0, 60);
	return "<" + e.localName + (e.id ? ' id="' + e.id + '"' : "") + cls + ">" + (text ? ' "' + text + '"' : "");
}`

// receivesJS tells whether a click that lands on hit acts on this element. The
// second look, by position, resolves pseudo-elements to the element they
// decorate; the element's own root is asked because it may be a closed one.
const receivesJS = `function(hit, x, y) {
	const up = (n) => n.assignedSlot || n.parentNode || n.host;
	const acts = (hit) => {
		for (let n = hit; n; n = up(n)) {
			if (n === this || (n.localName === "label" && n.control === this)) return true;
			if (this.localName === "label" && n === this.control) return true;
		}
		for (let n = this; n; n = up(n)) if (n === hit) return hit.matches?.("a, button, label, summary") ?? false;
		return false;
	};
	return acts(hit) || acts(this.getRootNode().elementFromPoint?.(x, y));
}`

// blocker describes what is in the way in a frame, with its ref if it has one.
// Of an iframe's content it describes the iframe.
func (t *Tab) blocker(ctx context.Context, f *frame, hit cdp.FrameID, node cdp.BackendNodeID) string {
	c := f.session
	if hit != "" && hit != f.id {
		if o, err := cdp.Call(ctx, c, dom.GetFrameOwner, dom.GetFrameOwnerParams{FrameID: hit}); err == nil {
			node = o.BackendNodeID
		}
	}
	s := describe(ctx, c, node)
	t.mu.Lock()
	defer t.mu.Unlock()
	for name, r := range t.refs {
		if r.node == node && r.f.session == c {
			return s + " [" + name + "]"
		}
	}
	return s
}

// describe names a node of any frame of the session.
func describe(ctx context.Context, c *cdpconn.Session, node cdp.BackendNodeID) string {
	o, err := cdp.Call(ctx, c, dom.ResolveNode, dom.ResolveNodeParams{BackendNodeID: node})
	if err != nil {
		return "another element"
	}
	e := &element{f: &frame{session: c}, obj: o.Object.ObjectID}
	defer e.close(ctx)
	s := "another element"
	e.call(ctx, describeJS, &s)
	return s
}

func (e *element) noBox() error {
	return fmt.Errorf("%s is not visible: it has no size or is hidden; it may appear after another action, then take a new snapshot", e.name)
}

// boxes returns the element's rectangles, one per line for wrapped inline
// content, relative to the innermost of the views.
func (e *element) boxes(ctx context.Context) ([]rect, []view, error) {
	views, err := e.f.views(ctx)
	if err != nil {
		return nil, nil, err
	}
	q, err := cdp.Call(ctx, e.f.session, dom.GetContentQuads, dom.GetContentQuadsParams{BackendNodeID: e.node})
	if ctx.Err() != nil {
		return nil, nil, err
	}
	var out []rect
	for _, q := range q.Quads {
		if r := bounds(q); !r.empty() {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, nil, e.noBox()
	}
	return out, views, nil
}

// reveal scrolls the element into view and waits until it stops moving:
// scrolling can be smooth, and it reaches outer processes asynchronously.
func (e *element) reveal(ctx context.Context) ([]rect, []view, error) {
	if _, err := cdp.Call(ctx, e.f.session, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{BackendNodeID: e.node}); err != nil {
		if ctx.Err() != nil {
			return nil, nil, err
		}
		return nil, nil, e.noBox()
	}
	return e.still(ctx)
}

func (e *element) still(ctx context.Context) ([]rect, []view, error) {
	var last rect
	for i := 0; ; i++ {
		boxes, views, err := e.boxes(ctx)
		if err != nil {
			return nil, nil, err
		}
		now := views[len(views)-1].out(boxes[0])
		if i > 0 && now == last || i == 20 { // something animated may never rest
			return boxes, views, nil
		}
		last = now
		if err := sleep(ctx, 40*time.Millisecond); err != nil {
			return nil, nil, err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// visible clips a rectangle of the innermost view by all views.
func visible(r rect, views []view) rect {
	in := views[len(views)-1]
	for _, v := range views {
		o := v.out(rect{0, 0, v.w, v.h})
		r = r.intersect(rect{(o.x0 - in.dx) / in.sx, (o.y0 - in.dy) / in.sy, (o.x1 - in.dx) / in.sx, (o.y1 - in.dy) / in.sy})
	}
	return r
}

// probes are the spots to try, as fractions of the visible part.
var probes = [][2]float64{{.5, .5}, {.25, .5}, {.75, .5}, {.5, .25}, {.5, .75}, {.1, .5}, {.9, .5}}

// aim returns a point in the tab's viewport where a click reaches the element.
func (e *element) aim(ctx context.Context) (x, y float64, err error) {
	boxes, views, err := e.reveal(ctx)
	if err != nil {
		return 0, 0, err
	}
	x, y, blocker, err := e.pick(ctx, boxes, views)
	if err != nil || blocker == "" {
		return x, y, err
	}
	// A sticky header or footer may cover it where it is now.
	if err := e.call(ctx, `function() { this.scrollIntoView({block: "center", inline: "center", behavior: "instant"}) }`, nil); err != nil {
		return 0, 0, err
	}
	if boxes, views, err = e.still(ctx); err != nil {
		return 0, 0, err
	}
	if x, y, blocker, err = e.pick(ctx, boxes, views); err != nil {
		return 0, 0, err
	}
	if blocker != "" {
		return 0, 0, fmt.Errorf("%s cannot be clicked: %s", e.name, blocker)
	}
	return x, y, nil
}

func (e *element) pick(ctx context.Context, boxes []rect, views []view) (x, y float64, blocker string, err error) {
	for _, b := range boxes[:min(len(boxes), 3)] {
		r := visible(b, views)
		if r.empty() {
			continue
		}
		for _, p := range probes {
			px, py := r.at(p[0], p[1])
			why, err := e.hit(ctx, px, py, views)
			if err != nil {
				return 0, 0, "", err
			}
			if why == "" {
				o := views[len(views)-1].out(rect{px, py, px, py})
				return o.x0, o.y0, "", nil
			}
			if blocker == "" {
				blocker = why
			}
		}
	}
	if blocker == "" {
		blocker = "it is scrolled or clipped out of view"
	}
	return 0, 0, blocker, nil
}

// hit reports what keeps a click at a point of the innermost view from
// reaching the element, or "".
func (e *element) hit(ctx context.Context, x, y float64, views []view) (string, error) {
	in := views[len(views)-1]
	tab := in.out(rect{x, y, x, y})
	for i, v := range views {
		vx, vy := (tab.x0-v.dx)/v.sx, (tab.y0-v.dy)/v.sy
		n, err := cdp.Call(ctx, v.f.session, dom.GetNodeForLocation, dom.GetNodeForLocationParams{
			X: int64(math.Floor(vx + v.scrollX)), Y: int64(math.Floor(vy + v.scrollY)),
		})
		if ctx.Err() != nil {
			return "", err
		}
		if err != nil {
			return "nothing at its position reacts to the mouse", nil
		}
		if i < len(views)-1 {
			if n.BackendNodeID != v.owner {
				return "its iframe is covered by " + e.t.blocker(ctx, v.f, n.FrameID, n.BackendNodeID), nil
			}
			continue
		}
		if n.BackendNodeID == e.node {
			return "", nil
		}
		if n.FrameID != e.f.id {
			var isFrame bool
			if err := e.call(ctx, `function() { return "contentWindow" in this }`, &isFrame); err != nil || isFrame {
				return "", err
			}
			return "it is covered by " + e.t.blocker(ctx, v.f, n.FrameID, n.BackendNodeID), nil
		}
		o, err := cdp.Call(ctx, v.f.session, dom.ResolveNode, dom.ResolveNodeParams{BackendNodeID: n.BackendNodeID, ExecutionContextID: e.world})
		if err != nil {
			return "the page is changing; try again", ctx.Err()
		}
		var ok bool
		err = e.call(ctx, receivesJS, &ok, o.Object.ObjectID, vx, vy)
		cdp.Call(ctx, v.f.session, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: o.Object.ObjectID})
		if err != nil {
			return "", err
		}
		if !ok {
			return "it is covered by " + e.t.blocker(ctx, v.f, n.FrameID, n.BackendNodeID), nil
		}
	}
	return "", nil
}

func (t *Tab) checkPoint(ctx context.Context, p Point) error {
	m, err := cdp.Call(ctx, t.cdp, page.GetLayoutMetrics, cdp.Empty{})
	if err != nil {
		return err
	}
	w, h := m.CSSLayoutViewport.ClientWidth, m.CSSLayoutViewport.ClientHeight
	if !(p.X >= 0 && p.Y >= 0 && p.X < float64(w) && p.Y < float64(h)) {
		return fmt.Errorf("point (%g, %g) is outside the %dx%d viewport; scroll first", p.X, p.Y, w, h)
	}
	return nil
}

func (t *Tab) mouse(ctx context.Context, typ input.DispatchMouseEventType, x, y float64, button string, count int) error {
	p := input.DispatchMouseEventParams{Type: typ, X: x, Y: y, Button: input.MouseButton(button), ClickCount: int64(count)}
	if typ != input.DispatchMouseEventTypeMouseReleased {
		p.Buttons = mouseButtons[button]
	}
	return second(cdp.Call(ctx, t.cdp, input.DispatchMouseEvent, p))
}

// release undoes a press. If a dialog interrupted the action, that happens once
// the dialog closes, because Chromium drops input until then. A press that
// closed the tab needs no release.
func (t *Tab) release(ctx context.Context, fn func(context.Context) error) error {
	if ctx.Err() != nil {
		go func() {
			closed := func() bool { d, _ := t.status(); return d == nil || t.gone() }
			if t.s.waitFor(t.s.context(), closed) != nil {
				return
			}
			ctx, cancel := context.WithTimeout(t.s.context(), actionTimeout)
			defer cancel()
			fn(ctx)
		}()
		return context.Cause(ctx)
	}
	if err := fn(ctx); !errors.Is(err, cdpconn.ErrDetached) {
		return err
	}
	return nil
}

// Click presses a button ("left", "right" or "middle") count times.
func (t *Tab) Click(ctx context.Context, at Point, button string, count int) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	if button == "" {
		button = "left"
	}
	if mouseButtons[button] == 0 {
		return fmt.Errorf("unknown mouse button %q: use left, right or middle", button)
	}
	x, y := at.X, at.Y
	if at.Ref == "" {
		if err := t.checkPoint(ctx, at); err != nil {
			return err
		}
	} else {
		e, err := t.resolve(ctx, at.Ref)
		if err != nil {
			return err
		}
		defer e.close(ctx)
		var problem string
		if err := e.call(ctx, `function(left) {
			if (this.matches?.(":disabled")) return "is disabled";
			const s = this.closest?.("select");
			// Its popup is drawn outside the page, where neither snapshots nor clicks reach.
			if (left && s && !s.multiple && s.size < 2) return "is a native dropdown: select an option by value or label instead of clicking";
			if (left && this.localName === "input" && this.type === "file") return "opens a file chooser: use upload_file";
			return "";
		}`, &problem, button == "left"); err != nil {
			return err
		}
		if problem != "" {
			return fmt.Errorf("%s %s", e.name, problem)
		}
		if x, y, err = e.aim(ctx); err != nil {
			label := e.label(ctx)
			if label == nil {
				return err
			}
			defer label.close(ctx)
			var err2 error
			if x, y, err2 = label.aim(ctx); err2 != nil {
				return err
			}
		}
	}
	if err := t.mouse(ctx, input.DispatchMouseEventTypeMouseMoved, x, y, "", 0); err != nil {
		return err
	}
	for i := 1; i <= max(count, 1); i++ {
		err := t.mouse(ctx, input.DispatchMouseEventTypeMousePressed, x, y, button, i)
		up := t.release(ctx, func(ctx context.Context) error {
			return t.mouse(ctx, input.DispatchMouseEventTypeMouseReleased, x, y, button, i)
		})
		if errors.Is(err, cdpconn.ErrDetached) {
			return nil
		}
		if err = errors.Join(err, up); err != nil {
			return err
		}
	}
	return t.Settle(ctx)
}

// label returns the label of a form control, which pages often show in place of
// the hidden control, or nil.
func (e *element) label(ctx context.Context) *element {
	r, err := cdp.Call(ctx, e.f.session, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		FunctionDeclaration: `function() { return this.labels?.[0] ?? null }`, ObjectID: e.obj,
	})
	if err != nil || r.Result.ObjectID == "" {
		return nil
	}
	l := *e
	l.obj = r.Result.ObjectID
	n, err := cdp.Call(ctx, e.f.session, dom.DescribeNode, dom.DescribeNodeParams{ObjectID: l.obj})
	if err != nil {
		l.close(ctx)
		return nil
	}
	l.node = n.Node.BackendNodeID
	return &l
}

// Hover moves the mouse over a point, for menus and tooltips.
func (t *Tab) Hover(ctx context.Context, at Point) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	x, y := at.X, at.Y
	if at.Ref == "" {
		if err := t.checkPoint(ctx, at); err != nil {
			return err
		}
	} else {
		e, err := t.resolve(ctx, at.Ref)
		if err != nil {
			return err
		}
		defer e.close(ctx)
		if x, y, err = e.aim(ctx); err != nil {
			return err
		}
	}
	if err := t.mouse(ctx, input.DispatchMouseEventTypeMouseMoved, x, y, "", 0); err != nil {
		return err
	}
	return t.Settle(ctx)
}

// Upload gives files to a file input, or to whatever file chooser opens when
// the element is clicked.
func (t *Tab) Upload(ctx context.Context, ref string, files []File) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	paths, err := t.s.saveUploads(files)
	if err != nil {
		return err
	}
	e, err := t.resolve(ctx, ref)
	if err != nil {
		return err
	}
	defer e.close(ctx)
	if e, err = e.control(ctx); err != nil {
		return err
	}
	defer e.close(ctx)
	var isInput bool
	if err := e.call(ctx, `function() { return this.localName === "input" && this.type === "file" }`, &isInput); err != nil {
		return err
	}
	if isInput {
		if _, err := cdp.Call(ctx, e.f.session, dom.SetFileInputFiles, dom.SetFileInputFilesParams{Files: paths, ObjectID: e.obj}); err != nil {
			return err
		}
		return t.Settle(ctx)
	}

	opened := make(chan page.EventFileChooserOpened, 1)
	defer e.f.session.Listen(func(method string, params jsonv2.Value) {
		var ev page.EventFileChooserOpened
		if method == page.FileChooserOpened.Method && jsonv2.Unmarshal(params, &ev) == nil {
			select {
			case opened <- ev:
			default:
			}
		}
	})()
	if _, err := cdp.Call(ctx, e.f.session, page.SetInterceptFileChooserDialog, page.SetInterceptFileChooserDialogParams{Enabled: true}); err != nil {
		return err
	}
	defer t.release(ctx, func(ctx context.Context) error {
		return second(cdp.Call(ctx, e.f.session, page.SetInterceptFileChooserDialog, page.SetInterceptFileChooserDialogParams{}))
	})
	if err := t.Click(ctx, Point{Ref: ref}, "left", 1); err != nil {
		return err
	}
	select {
	case ev := <-opened:
		if len(paths) > 1 && ev.Mode != page.FileChooserOpenedModeSelectMultiple {
			return errors.New("this page takes only one file at a time")
		}
		if _, err := cdp.Call(ctx, e.f.session, dom.SetFileInputFiles, dom.SetFileInputFilesParams{Files: paths, BackendNodeID: ev.BackendNodeID}); err != nil {
			return err
		}
		return t.Settle(ctx)
	case <-time.After(2 * time.Second):
		return fmt.Errorf("%s was clicked, but no file chooser opened; use the ref of the upload button or file field", e.name)
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// locate returns the drag position of a point without scrolling.
func (t *Tab) locate(ctx context.Context, p Point, e *element) (x, y float64, err error) {
	if e == nil {
		return p.X, p.Y, t.checkPoint(ctx, p)
	}
	boxes, views, err := e.still(ctx)
	if err != nil {
		return 0, 0, err
	}
	r := visible(boxes[0], views)
	if r.empty() {
		return 0, 0, fmt.Errorf("%s is out of view: both ends of a drag must be visible at once", e.name)
	}
	r = views[len(views)-1].out(r)
	x, y = r.at(.5, .5)
	return x, y, nil
}

// Drag moves from one point to another with the left button held.
func (t *Tab) Drag(ctx context.Context, from, to Point) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	var ends [2]*element
	for i, p := range []Point{to, from} { // from last, as it must stay hittable
		if p.Ref == "" {
			continue
		}
		e, err := t.resolve(ctx, p.Ref)
		if err != nil {
			return err
		}
		defer e.close(ctx)
		if i == 0 {
			_, _, err = e.reveal(ctx)
		} else {
			_, _, err = e.aim(ctx)
		}
		if err != nil {
			return err
		}
		ends[i] = e
	}
	x1, y1, err := t.locate(ctx, to, ends[0])
	if err != nil {
		return err
	}
	x0, y0, err := t.locate(ctx, from, ends[1])
	if err != nil {
		return err
	}
	if e := ends[1]; e != nil { // the centre may be covered while another part is not
		boxes, views, err := e.boxes(ctx)
		if err != nil {
			return err
		}
		x, y, blocker, err := e.pick(ctx, boxes, views)
		if err != nil {
			return err
		}
		if blocker == "" {
			x0, y0 = x, y
		}
	}

	// Native drag and drop would hand over to the operating system. Intercepted,
	// it is continued with drag events below.
	drags := make(chan *input.DragData, 1)
	defer t.cdp.Listen(func(method string, params jsonv2.Value) {
		var ev input.EventDragIntercepted
		if method == input.DragIntercepted.Method && jsonv2.Unmarshal(params, &ev) == nil {
			select {
			case drags <- ev.Data:
			default:
			}
		}
	})()
	if _, err := cdp.Call(ctx, t.cdp, input.SetInterceptDrags, input.SetInterceptDragsParams{Enabled: true}); err != nil {
		return err
	}
	defer t.release(ctx, func(ctx context.Context) error {
		return second(cdp.Call(ctx, t.cdp, input.SetInterceptDrags, input.SetInterceptDragsParams{}))
	})

	if err := t.mouse(ctx, input.DispatchMouseEventTypeMouseMoved, x0, y0, "", 0); err != nil {
		return err
	}
	err = t.mouse(ctx, input.DispatchMouseEventTypeMousePressed, x0, y0, "left", 1)
	if err == nil {
		err = t.dragTo(ctx, x0, y0, x1, y1, drags)
	}
	up := t.release(ctx, func(ctx context.Context) error {
		return t.mouse(ctx, input.DispatchMouseEventTypeMouseReleased, x1, y1, "left", 1)
	})
	if err = errors.Join(err, up); err != nil {
		return err
	}
	return t.Settle(ctx)
}

func (t *Tab) dragTo(ctx context.Context, x0, y0, x1, y1 float64, drags <-chan *input.DragData) error {
	var data *input.DragData
	move := func(f float64) error {
		x, y := x0+(x1-x0)*f, y0+(y1-y0)*f
		if data != nil {
			return t.dragEvent(ctx, input.DispatchDragEventTypeDragOver, x, y, data)
		}
		return t.mouse(ctx, input.DispatchMouseEventTypeMouseMoved, x, y, "left", 0)
	}
	const steps = 12
	for i := 1; i <= steps+1; i++ {
		if err := move(min(float64(i)/steps, 1)); err != nil {
			return err
		}
		pause := 15 * time.Millisecond
		if i == 3 { // by now a native drag has started; its event is asynchronous
			pause = 100 * time.Millisecond
		}
		select {
		case d := <-drags:
			data = d
			f := float64(i) / steps
			if err := t.dragEvent(ctx, input.DispatchDragEventTypeDragEnter, x0+(x1-x0)*f, y0+(y1-y0)*f, data); err != nil {
				return err
			}
		case <-time.After(pause):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	if data == nil {
		return nil
	}
	// The page decides on dragover whether it accepts the drop.
	if err := move(1); err != nil {
		return err
	}
	return t.dragEvent(ctx, input.DispatchDragEventTypeDrop, x1, y1, data)
}

func (t *Tab) dragEvent(ctx context.Context, typ input.DispatchDragEventType, x, y float64, data *input.DragData) error {
	return second(cdp.Call(ctx, t.cdp, input.DispatchDragEvent, input.DispatchDragEventParams{Type: typ, X: x, Y: y, Data: data}))
}

// prepareJS readies an element for typing: it selects the old text if clear is
// set, otherwise it puts the caret at the end. Pickers get the value directly,
// as typing into them depends on the locale.
const prepareJS = `function(clear, text) {
	const input = this.localName === "input", area = this.localName === "textarea";
	// Code editors keep the text elsewhere, so only their own shortcut selects it all.
	if (!input && clear) return {selectAll: true};
	if (!input && !area) {
		if (!this.isContentEditable) return {};
		const range = document.createRange();
		range.selectNodeContents(this);
		range.collapse(false);
		getSelection().removeAllRanges();
		getSelection().addRange(range);
		return {};
	}
	if (["date", "time", "datetime-local", "month", "week", "color", "range"].includes(this.type)) {
		this.value = text;
		const ok = this.type === "range" ? Number(this.value) === Number(text) : this.value.toLowerCase() === text.toLowerCase();
		const examples = {date: "2025-01-31", time: "13:45", "datetime-local": "2025-01-31T13:45", month: "2025-01", week: "2025-W05", color: "#ff8800"};
		this.dispatchEvent(new Event("input", {bubbles: true, composed: true}));
		this.dispatchEvent(new Event("change", {bubbles: true}));
		if (!ok) return {error: this.type === "range" ? "does not accept this value; it became " + this.value : "needs a value like " + examples[this.type]};
		return {done: true};
	}
	if (clear) {
		this.select();
		return {empty: !this.value};
	}
	try {
		this.setSelectionRange(this.value.length, this.value.length);
	} catch { // email and number inputs do not allow it
		if (this.value) {
			this.select();
			return {collapse: true};
		}
	}
	return {};
}`

const typableJS = `function() {
	if (this.matches?.(":disabled")) return "is disabled";
	if (this.readOnly) return "is read-only";
	if (this.localName === "select") return "is a native dropdown: select an option instead of typing";
	if (this.localName === "button") return "is a button, which takes no text";
	if (this.localName === "a" && !this.isContentEditable) return "is a link, which takes no text";
	if (this.localName === "input" && ["checkbox", "radio", "button", "submit", "reset", "image", "file"].includes(this.type))
		return "is a " + this.type + " input, which takes no text";
	return "";
}`

// Type enters text into an element, or the focused one when ref is empty.
// clear replaces the existing value; submit presses Enter afterwards.
func (t *Tab) Type(ctx context.Context, ref, text string, clear, submit bool) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	done := false
	if ref != "" {
		var err error
		if done, err = t.focusForTyping(ctx, ref, text, clear); err != nil {
			return err
		}
	} else if err := t.checkFocus(ctx); err != nil {
		return err
	} else if clear {
		if err := t.selectAll(ctx, text == ""); err != nil {
			return err
		}
	}
	if !done {
		if err := t.enter(ctx, text); err != nil {
			return err
		}
	}
	if !submit {
		return nil
	}
	if err := t.press(ctx, nil, namedKeys["enter"]); err != nil && !errors.Is(err, cdpconn.ErrDetached) {
		return err
	}
	return t.Settle(ctx)
}

// checkFocus fails if typed text would go nowhere.
func (t *Tab) checkFocus(ctx context.Context) error {
	world, err := (&frame{id: t.mainFrame(), session: t.cdp}).world(ctx)
	if err != nil {
		return err
	}
	r, err := cdp.Call(ctx, t.cdp, runtime.Evaluate, runtime.EvaluateParams{
		Expression: `!document.activeElement || document.activeElement === document.body && !document.body.isContentEditable && document.designMode !== "on"`,
		ContextID:  world, ReturnByValue: on(),
	})
	if err != nil {
		return err
	}
	if string(r.Result.Value) == "true" {
		return errors.New("no field is focused: pass the ref of one, or click it first; for keyboard shortcuts use press_key")
	}
	return nil
}

func (t *Tab) selectAll(ctx context.Context, thenDelete bool) error {
	err := t.press(ctx, []key{namedKeys["control"]}, charKey('a'))
	if err == nil && thenDelete {
		err = t.press(ctx, nil, namedKeys["delete"])
	}
	return err
}

// focusForTyping reports done if the element already has the text.
func (t *Tab) focusForTyping(ctx context.Context, ref, text string, clear bool) (done bool, err error) {
	e, err := t.resolve(ctx, ref)
	if err != nil {
		return false, err
	}
	defer e.close(ctx)
	if e, err = e.control(ctx); err != nil {
		return false, err
	}
	defer e.close(ctx)
	var problem string
	if err := e.call(ctx, typableJS, &problem); err != nil {
		return false, err
	}
	if problem != "" {
		return false, fmt.Errorf("%s %s", e.name, problem)
	}
	if _, err := cdp.Call(ctx, e.f.session, dom.Focus, dom.FocusParams{ObjectID: e.obj}); err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		return false, fmt.Errorf("%s cannot take text: it is hidden or not focusable; choose a textbox, or click it first and take a new snapshot", e.name)
	}
	var r struct {
		Done     bool   `json:"done"`     // has the text already
		Empty    bool   `json:"empty"`    // nothing to clear
		Collapse bool   `json:"collapse"` // put the caret behind the selection
		All      bool   `json:"selectAll"`
		Error    string `json:"error"`
	}
	if err := e.call(ctx, prepareJS, &r, clear, text); err != nil {
		return false, err
	}
	switch {
	case r.Error != "":
		return false, fmt.Errorf("%s %s", e.name, r.Error)
	case r.All:
		return false, t.selectAll(ctx, text == "")
	case r.Collapse:
		return false, t.press(ctx, nil, namedKeys["arrowright"])
	case clear && text == "" && !r.Done && !r.Empty:
		return false, t.press(ctx, nil, namedKeys["delete"])
	}
	return r.Done, nil
}

// control returns the form control of a label, and any other element itself.
func (e *element) control(ctx context.Context) (*element, error) {
	r, err := cdp.Call(ctx, e.f.session, runtime.CallFunctionOn, runtime.CallFunctionOnParams{
		FunctionDeclaration: `function() { return this.localName === "label" && this.control || this }`, ObjectID: e.obj,
	})
	if err != nil {
		return nil, err
	}
	c := *e
	c.obj = r.Result.ObjectID
	return &c, nil
}

// enter types at the caret. Short plain text goes in as key presses, because
// some pages, such as autocomplete fields, react only to those.
func (t *Tab) enter(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	plain := func(r rune) bool { return r >= ' ' && r <= '~' }
	if len(text) > maxKeyedText || strings.ContainsFunc(text, func(r rune) bool { return !plain(r) }) {
		return second(cdp.Call(ctx, t.cdp, input.InsertText, input.InsertTextParams{Text: text}))
	}
	for _, r := range text {
		if err := t.press(ctx, nil, charKey(r)); err != nil {
			return err
		}
	}
	return nil
}

// PressKey presses a key or combination such as "Enter" or "Control+A".
func (t *Tab) PressKey(ctx context.Context, combo string) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	mods, k, err := parseCombo(combo)
	if err != nil {
		return err
	}
	if err := t.press(ctx, mods, k); err != nil && !errors.Is(err, cdpconn.ErrDetached) {
		return err
	}
	return t.Settle(ctx)
}

const selectJS = `function(values) {
	const select = this.closest?.("select") || (this.localName === "label" && this.control);
	if (select?.localName !== "select") return "is not a native dropdown: click it, then click an option from a new snapshot";
	if (select.matches(":disabled")) return "is disabled";
	if (values.length !== 1 && !select.multiple) return "takes exactly one option";
	const norm = (s) => s.replace(/\s+/g, " ").trim();
	const all = [...select.options], chosen = new Set();
	for (const v of values) {
		const o = all.find((o) => o.value === v) || all.find((o) => norm(o.label) === norm(v)) ||
			all.find((o) => norm(o.label).toLowerCase() === norm(v).toLowerCase());
		if (!o) {
			const list = all.slice(0, 50).map((o) => JSON.stringify(norm(o.label)) + (o.value === norm(o.label) ? "" : " (value " + JSON.stringify(o.value) + ")"));
			return "has no option " + JSON.stringify(v) + ". Options: " + list.join(", ") + (all.length > 50 ? ", and " + (all.length - 50) + " more" : "");
		}
		if (o.disabled || o.parentElement.disabled) return "has option " + JSON.stringify(v) + ", but it is disabled";
		chosen.add(o);
	}
	select.focus();
	if (select.multiple) for (const o of all) o.selected = chosen.has(o);
	else select.selectedIndex = [...chosen][0].index;
	select.dispatchEvent(new Event("input", {bubbles: true, composed: true}));
	select.dispatchEvent(new Event("change", {bubbles: true}));
	return "";
}`

// SelectOption chooses options of a <select> by value or label.
func (t *Tab) SelectOption(ctx context.Context, ref string, values []string) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	e, err := t.resolve(ctx, ref)
	if err != nil {
		return err
	}
	defer e.close(ctx)
	var problem string
	if err := e.call(ctx, selectJS, &problem, slices.Concat([]string{}, values)); err != nil {
		return err
	}
	if problem != "" {
		return fmt.Errorf("%s %s", e.name, problem)
	}
	return t.Settle(ctx)
}

// Scroll scrolls by CSS pixels, over an element when ref is set.
func (t *Tab) Scroll(ctx context.Context, ref string, dx, dy float64) error {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	var x, y float64
	if ref == "" {
		m, err := cdp.Call(ctx, t.cdp, page.GetLayoutMetrics, cdp.Empty{})
		if err != nil {
			return err
		}
		x, y = float64(m.CSSLayoutViewport.ClientWidth)/2, float64(m.CSSLayoutViewport.ClientHeight)/2
	} else {
		e, err := t.resolve(ctx, ref)
		if err != nil {
			return err
		}
		defer e.close(ctx)
		if _, _, err = e.reveal(ctx); err != nil {
			return err
		}
		if x, y, err = t.locate(ctx, Point{}, e); err != nil {
			return err
		}
	}
	p := input.DispatchMouseEventParams{Type: input.DispatchMouseEventTypeMouseWheel, X: x, Y: y}
	if _, err := cdp.Call(ctx, t.cdp, dispatchWheel, wheelParams{p, dx, dy}); err != nil {
		return err
	}
	return t.Settle(ctx)
}

// ScreenshotOptions selects what to capture; the default is the viewport.
type ScreenshotOptions struct {
	Ref      string
	FullPage bool
}

// Screenshot returns an image and its MIME type. Its pixels are CSS pixels, so
// viewport screenshots can be used to pick click coordinates.
func (t *Tab) Screenshot(ctx context.Context, opt ScreenshotOptions) (data []byte, mime string, err error) {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	var p page.CaptureScreenshotParams
	switch {
	case opt.Ref != "":
		e, err := t.resolve(ctx, opt.Ref)
		if err != nil {
			return nil, "", err
		}
		defer e.close(ctx)
		if err := e.clip(ctx, &p); err != nil {
			return nil, "", err
		}
	case opt.FullPage:
		m, err := cdp.Call(ctx, t.cdp, page.GetLayoutMetrics, cdp.Empty{})
		if err != nil {
			return nil, "", err
		}
		p.Clip = &page.Viewport{Width: math.Ceil(m.CSSContentSize.Width), Height: math.Ceil(m.CSSContentSize.Height), Scale: 1}
		p.CaptureBeyondViewport = on()
	}
	area := math.Inf(1)
	if c := p.Clip; c != nil {
		c.Width, c.Height = min(c.Width, maxShotWidth), min(c.Height, maxShotHeight)
		area = c.Width * c.Height
	}
	if area <= maxPNGArea {
		p.Format, mime = page.CaptureScreenshotFormatPng, "image/png"
	} else {
		quality := int64(80)
		p.Format, p.Quality, mime = page.CaptureScreenshotFormatJpeg, &quality, "image/jpeg"
	}
	r, err := cdp.Call(ctx, t.cdp, page.CaptureScreenshot, p)
	return r.Data, mime, err
}

// clip limits a screenshot to the element.
func (e *element) clip(ctx context.Context, p *page.CaptureScreenshotParams) error {
	boxes, views, err := e.reveal(ctx)
	if err != nil {
		return err
	}
	r := boxes[0]
	for _, b := range boxes[1:] {
		r = r.union(b)
	}
	// Parts outside the tab's viewport can be captured, but not those outside an
	// iframe's.
	top := views[0]
	r = views[len(views)-1].out(r)
	for _, v := range views[1:] {
		r = r.intersect(v.out(rect{0, 0, v.w, v.h}))
	}
	if r.empty() {
		return e.noBox()
	}
	if r.x0 < 0 || r.y0 < 0 || r.x1 > top.w || r.y1 > top.h {
		p.CaptureBeyondViewport = on()
	}
	// The clip is relative to the document.
	x, y := math.Floor(r.x0+top.scrollX), math.Floor(r.y0+top.scrollY)
	p.Clip = &page.Viewport{
		X: x, Y: y, Scale: 1,
		Width: math.Ceil(r.x1 + top.scrollX - x), Height: math.Ceil(r.y1 + top.scrollY - y),
	}
	return nil
}

// Evaluate runs JavaScript in the top frame and returns the result as JSON.
// script is an expression, a function to call, or a function body with return.
func (t *Tab) Evaluate(ctx context.Context, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	eval := func(js string) (runtime.EvaluateResult, error) {
		return cdp.Call(ctx, t.cdp, runtime.Evaluate, runtime.EvaluateParams{
			Expression: js, AwaitPromise: on(), ReturnByValue: on(), UserGesture: on(),
		})
	}
	r, err := eval(script)
	// Neither a syntax error nor a function expression has run anything yet.
	if err == nil {
		if d := r.ExceptionDetails; d != nil && d.Exception != nil && strings.HasPrefix(d.Exception.Description, "SyntaxError: ") &&
			(strings.Contains(d.Exception.Description, "Illegal return") || strings.Contains(d.Exception.Description, "await is only valid")) {
			r, err = eval("(async () => {" + script + "\n})()")
		} else if d == nil && r.Result.Type == runtime.RemoteObjectTypeFunction {
			r, err = eval("(" + strings.TrimRight(strings.TrimSpace(script), ";") + "\n)()")
		}
	}
	if err != nil {
		return "", err
	}
	if r.ExceptionDetails != nil {
		return "", fmt.Errorf("JavaScript error: %w", jsError(r.ExceptionDetails))
	}
	switch {
	case r.Result.UnserializableValue != "": // NaN, Infinity, -0 or a BigInt
		return `"` + string(r.Result.UnserializableValue) + `"`, nil
	case len(r.Result.Value) == 0:
		return "null", nil
	}
	v := r.Result.Value
	// Chromium escapes all non-ASCII characters, which costs tokens.
	v.Format()
	return string(v), nil
}

// WaitOptions lists conditions; all that are set must hold.
type WaitOptions struct {
	Text     string // visible in any frame
	TextGone string
	URL      string // substring of the current URL
	Download bool   // no download in progress and one of the latest action finished
}

// WaitFor polls until the conditions hold or ctx ends.
func (t *Tab) WaitFor(ctx context.Context, opt WaitOptions) error {
	if opt == (WaitOptions{}) {
		return errors.New("nothing to wait for: set at least one condition")
	}
	var unmet string
	for {
		now := t.unmet(ctx, opt)
		if now == "" {
			return nil
		}
		if ctx.Err() == nil || unmet == "" { // else the check itself was cut short
			unmet = now
		}
		select {
		case <-time.After(waitPollInterval):
		case <-t.cdp.Done():
			return fmt.Errorf("the tab was closed while waiting for %s", unmet)
		case <-ctx.Done():
			if err := context.Cause(ctx); !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("still waiting for %s", unmet)
		}
	}
}

// unmet names the first condition that does not hold. Errors count as unmet,
// since a page that is navigating cannot be asked.
func (t *Tab) unmet(ctx context.Context, opt WaitOptions) string {
	if opt.URL != "" {
		if url := t.info(ctx).URL; !strings.Contains(url, opt.URL) {
			return fmt.Sprintf("a URL containing %q (it is %s)", opt.URL, url)
		}
	}
	if opt.Download {
		var finished bool
		for _, d := range t.s.Downloads() {
			if d.State == "inProgress" {
				return fmt.Sprintf("the download of %q", d.Name)
			}
			finished = finished || d.State == "completed" && d.Recent
		}
		if !finished {
			return "a download"
		}
	}
	if opt.Text != "" {
		if ok, err := t.ContainsText(ctx, opt.Text); err != nil || !ok {
			return fmt.Sprintf("the text %q to appear", opt.Text)
		}
	}
	if opt.TextGone != "" {
		if ok, err := t.ContainsText(ctx, opt.TextGone); err != nil || ok {
			return fmt.Sprintf("the text %q to disappear", opt.TextGone)
		}
	}
	return ""
}
