package browser

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

// frameTimeout bounds work in a single iframe, so that a hung one is left out
// instead of failing the whole page.
const frameTimeout = 3 * time.Second

// frame is one document's place in the page.
type frame struct {
	id      cdp.FrameID
	loader  cdp.LoaderID // changes whenever the document is replaced
	url     string
	pdf     bool
	session *cdpconn.Session
	parent  *frame            // nil for the top frame
	owner   cdp.BackendNodeID // the iframe element, a node of the parent; set by snapshots
}

// nodeKey identifies a DOM node for as long as its document lives.
type nodeKey struct {
	frame  cdp.FrameID
	loader cdp.LoaderID
	node   cdp.BackendNodeID
}

type ref struct {
	nodeKey
	f *frame
}

// loadFrames lists the frames of all processes, top frame first. Each session
// only knows the frames of its own process.
func (t *Tab) loadFrames(ctx context.Context) ([]*frame, error) {
	t.mu.Lock()
	sessions := append([]*cdpconn.Session{t.cdp}, slices.Collect(maps.Values(t.frames))...)
	t.mu.Unlock()

	trees := make([]*page.FrameTree, len(sessions))
	errs := make([]error, len(sessions))
	var wg sync.WaitGroup
	for i, c := range sessions {
		wg.Go(func() {
			ctx := ctx
			if i > 0 {
				var cancel func()
				ctx, cancel = context.WithTimeout(ctx, frameTimeout)
				defer cancel()
			}
			r, err := cdp.Call(ctx, c, page.GetFrameTree, cdp.Empty{})
			trees[i], errs[i] = r.FrameTree, err
		})
	}
	wg.Wait()
	if errs[0] != nil {
		return nil, errs[0]
	}

	var all []*frame
	byID := map[cdp.FrameID]*frame{}
	parents := map[*frame]cdp.FrameID{}
	for i, tree := range trees {
		walkFrames(tree, func(f *cdp.Frame) {
			if byID[f.ID] != nil {
				return
			}
			n := &frame{id: f.ID, loader: f.LoaderID, url: f.URL, pdf: f.MimeType == "application/pdf", session: sessions[i]}
			byID[f.ID], parents[n] = n, f.ParentID
			all = append(all, n)
		})
	}
	for _, f := range all {
		f.parent = byID[parents[f]]
	}
	// A frame whose parent did not answer cannot be placed.
	return slices.DeleteFunc(all, func(f *frame) bool {
		for f.parent != nil {
			f = f.parent
		}
		return f != all[0]
	}), nil
}

func walkFrames(t *page.FrameTree, fn func(*cdp.Frame)) {
	if t == nil || t.Frame == nil {
		return
	}
	fn(t.Frame)
	for _, c := range t.ChildFrames {
		walkFrames(c, fn)
	}
}

// world returns an isolated JavaScript world of the frame, where the page
// cannot have replaced any built-ins. Chromium reuses it between calls.
func (f *frame) world(ctx context.Context) (runtime.ExecutionContextID, error) {
	r, err := cdp.Call(ctx, f.session, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{FrameID: f.id, WorldName: "browser-mcp"})
	return r.ExecutionContextID, err
}

// element is a resolved ref. Close it to let the page free the node.
type element struct {
	t     *Tab
	name  string
	f     *frame
	node  cdp.BackendNodeID
	world runtime.ExecutionContextID
	obj   runtime.RemoteObjectID
}

func (t *Tab) resolve(ctx context.Context, name string) (*element, error) {
	name = strings.Trim(strings.TrimSpace(name), "[]")
	t.mu.Lock()
	r, ok := t.refs[name]
	t.mu.Unlock()
	stale := fmt.Errorf("%q does not match any element now: the page changed or the ref is wrong; take a new snapshot", name)
	if !ok {
		return nil, stale
	}
	fail := func(err error) (*element, error) {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, stale
	}
	tree, err := cdp.Call(ctx, r.f.session, page.GetFrameTree, cdp.Empty{})
	if err != nil {
		return fail(err)
	}
	live := false
	walkFrames(tree.FrameTree, func(f *cdp.Frame) { live = live || f.ID == r.frame && f.LoaderID == r.loader })
	if !live {
		return nil, stale
	}
	e := &element{t: t, name: name, f: r.f, node: r.node}
	if e.world, err = r.f.world(ctx); err != nil {
		return fail(err)
	}
	o, err := cdp.Call(ctx, r.f.session, dom.ResolveNode, dom.ResolveNodeParams{BackendNodeID: r.node, ExecutionContextID: e.world})
	if err != nil {
		return fail(err)
	}
	e.obj = o.Object.ObjectID
	var connected bool
	if err := e.call(ctx, `function() { return this.isConnected }`, &connected); err != nil || !connected {
		e.close(ctx)
		return fail(err)
	}
	return e, nil
}

func (e *element) close(ctx context.Context) {
	cdp.Call(ctx, e.f.session, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: e.obj})
}

// call runs a JavaScript function with the element as this. Arguments are JSON
// values or, as runtime.RemoteObjectID, objects of the same world.
func (e *element) call(ctx context.Context, fn string, result any, args ...any) error {
	p := runtime.CallFunctionOnParams{FunctionDeclaration: fn, ObjectID: e.obj, ReturnByValue: on()}
	for _, a := range args {
		if id, ok := a.(runtime.RemoteObjectID); ok {
			p.Arguments = append(p.Arguments, &runtime.CallArgument{ObjectID: id})
			continue
		}
		raw, err := jsonv2.Marshal(a)
		if err != nil {
			return err
		}
		p.Arguments = append(p.Arguments, &runtime.CallArgument{Value: raw})
	}
	r, err := cdp.Call(ctx, e.f.session, runtime.CallFunctionOn, p)
	if err != nil {
		return err
	}
	if r.ExceptionDetails != nil {
		return jsError(r.ExceptionDetails)
	}
	if result == nil || len(r.Result.Value) == 0 {
		return nil
	}
	return jsonv2.Unmarshal(r.Result.Value, result)
}

func jsError(d *runtime.ExceptionDetails) error {
	msg := d.Text
	if x := d.Exception; x != nil {
		switch {
		case x.Description != "":
			msg = x.Description
		case len(x.Value) > 0:
			msg += " " + string(x.Value)
		}
	}
	return errors.New(msg)
}

type rect struct{ x0, y0, x1, y1 float64 }

func (r rect) empty() bool { return r.x1-r.x0 < 1 || r.y1-r.y0 < 1 }

func (r rect) intersect(o rect) rect {
	return rect{max(r.x0, o.x0), max(r.y0, o.y0), min(r.x1, o.x1), min(r.y1, o.y1)}
}

func (r rect) union(o rect) rect {
	return rect{min(r.x0, o.x0), min(r.y0, o.y0), max(r.x1, o.x1), max(r.y1, o.y1)}
}

func (r rect) at(fx, fy float64) (x, y float64) {
	return r.x0 + (r.x1-r.x0)*fx, r.y0 + (r.y1-r.y0)*fy
}

func bounds(q dom.Quad) rect {
	if len(q) != 8 {
		return rect{}
	}
	return rect{min(q[0], q[2], q[4], q[6]), min(q[1], q[3], q[5], q[7]), max(q[0], q[2], q[4], q[6]), max(q[1], q[3], q[5], q[7])}
}

// view is the viewport of one process's topmost frame. CDP reports geometry
// relative to it, also for nodes in same-process iframes. (x, y) in the view is
// (dx+x*sx, dy+y*sy) in the tab's viewport.
type view struct {
	f                    *frame
	owner                cdp.BackendNodeID // iframe element inside this view that leads to the element
	scrollX, scrollY     float64
	w, h, dx, dy, sx, sy float64
}

func (v view) out(r rect) rect {
	return rect{v.dx + r.x0*v.sx, v.dy + r.y0*v.sy, v.dx + r.x1*v.sx, v.dy + r.y1*v.sy}
}

// views returns the viewports around a frame, the tab's own first.
func (f *frame) views(ctx context.Context) ([]view, error) {
	var vs []view
	var owner cdp.BackendNodeID
	for {
		m, err := cdp.Call(ctx, f.session, page.GetLayoutMetrics, cdp.Empty{})
		if err != nil {
			return nil, err
		}
		l := m.CSSLayoutViewport
		vs = append(vs, view{
			f: f, owner: owner, sx: 1, sy: 1,
			w: float64(l.ClientWidth), h: float64(l.ClientHeight), scrollX: float64(l.PageX), scrollY: float64(l.PageY),
		})
		for f.parent != nil && f.parent.session == f.session {
			f = f.parent
		}
		if f.parent == nil {
			break
		}
		owner, f = f.owner, f.parent
	}
	slices.Reverse(vs)
	for i := 1; i < len(vs); i++ {
		outer, v := vs[i-1], &vs[i]
		b, err := cdp.Call(ctx, outer.f.session, dom.GetBoxModel, dom.GetBoxModelParams{BackendNodeID: outer.owner})
		if err != nil {
			return nil, err
		}
		content, border := bounds(b.Model.Content), bounds(b.Model.Border)
		box := outer.out(content)
		v.dx, v.dy = box.x0, box.y0
		// The model's size is the layout size, its quads include CSS transforms.
		v.sx = outer.sx * scale(border.x1-border.x0, b.Model.Width)
		v.sy = outer.sy * scale(border.y1-border.y0, b.Model.Height)
	}
	return vs, nil
}

func scale(shown float64, layout int64) float64 {
	// The layout size is rounded to whole pixels.
	if d := shown - float64(layout); layout == 0 || (d > -1 && d < 1) {
		return 1
	}
	return shown / float64(layout)
}
