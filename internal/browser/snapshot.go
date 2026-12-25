package browser

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

const (
	maxSnapshot  = 50_000 // characters
	maxName      = 500
	maxURL       = 100
	maxTextRun   = 200 // neighbouring texts are joined until a line is this long
	maxOptions   = 15
	maxClickable = 10 // lines inside a clickable generic; larger ones only delegate events
)

// SnapshotOptions narrows a snapshot.
type SnapshotOptions struct {
	Filter string // keep only lines containing this text, with their ancestors
	Ref    string // start at this element
}

// Snapshot describes the page as an indented outline with element refs.
func (t *Tab) Snapshot(ctx context.Context, opt SnapshotOptions) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	var start *element
	if opt.Ref != "" {
		var err error
		if start, err = t.resolve(ctx, opt.Ref); err != nil {
			return "", err
		}
		defer start.close(ctx)
	}
	frames, docs, err := t.loadPage(ctx)
	if err != nil {
		return "", err
	}

	doc, root := docs[frames[0].id], accessibility.NodeID("")
	if start != nil {
		if doc = docs[start.f.id]; doc != nil {
			root = doc.find(start.node)
		}
		if root == "" {
			return "", fmt.Errorf("%s is hidden, so there is nothing to describe", start.name)
		}
	} else if len(doc.ax) > 0 {
		root = doc.ax[0].NodeID
	}
	items := tidy(doc.build(root, scope{}))
	return t.render(frames, items, opt.Filter), nil
}

// loadPage reads all frames and their documents. It starts over if a navigation
// replaces the page meanwhile, as the refs would not work.
func (t *Tab) loadPage(ctx context.Context) ([]*frame, map[cdp.FrameID]*document, error) {
	frames, err := t.loadFrames(ctx)
	if err != nil {
		return nil, nil, err
	}
	for try := 0; ; try++ {
		docs, err := loadDocs(ctx, frames)
		now, err2 := cdp.Call(ctx, t.cdp, page.GetFrameTree, cdp.Empty{})
		if err2 != nil {
			return nil, nil, err2
		}
		if now.FrameTree.Frame.LoaderID == frames[0].loader || try == 2 {
			return frames, docs, err
		}
		if frames, err = t.loadFrames(ctx); err != nil {
			return nil, nil, err
		}
	}
}

// document is the accessibility tree of one frame.
type document struct {
	f         *frame
	ax        []*accessibility.Node
	byID      map[accessibility.NodeID]*accessibility.Node
	labels    map[string]bool // names of form controls, whose labels need no repeating
	clickable map[cdp.BackendNodeID]bool
	children  map[cdp.BackendNodeID]*document // by iframe element
}

// loadDocs fetches all frames' trees. Only the top frame is required.
func loadDocs(ctx context.Context, frames []*frame) (map[cdp.FrameID]*document, error) {
	docs := make([]*document, len(frames))
	clickable := map[*cdpconn.Session]map[cdp.BackendNodeID]bool{}
	var mu sync.Mutex
	var topErr error
	var wg sync.WaitGroup
	for i, f := range frames {
		if clickable[f.session] == nil {
			set := map[cdp.BackendNodeID]bool{}
			clickable[f.session] = set
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(ctx, frameTimeout)
				defer cancel()
				loadClickable(ctx, f.session, set)
			})
		}
		set := clickable[f.session]
		wg.Go(func() {
			ctx := ctx
			if i > 0 {
				var cancel func()
				ctx, cancel = context.WithTimeout(ctx, frameTimeout)
				defer cancel()
				o, err := cdp.Call(ctx, f.parent.session, dom.GetFrameOwner, dom.GetFrameOwnerParams{FrameID: f.id})
				if err != nil {
					return
				}
				f.owner = o.BackendNodeID
			}
			r, err := cdp.Call(ctx, f.session, accessibility.GetFullAXTree, accessibility.GetFullAXTreeParams{FrameID: f.id})
			if err != nil {
				if i == 0 {
					mu.Lock()
					topErr = err
					mu.Unlock()
				}
				return
			}
			docs[i] = newDocument(f, r.Nodes, set)
		})
	}
	wg.Wait()
	if topErr != nil {
		return nil, topErr
	}
	byID := map[cdp.FrameID]*document{}
	for _, d := range docs {
		if d != nil {
			byID[d.f.id] = d
		}
	}
	for _, d := range byID {
		if d.f.parent != nil {
			if p := byID[d.f.parent.id]; p != nil {
				p.children[d.f.owner] = d
			}
		}
	}
	return byID, nil
}

// loadClickable finds elements with click listeners, which the accessibility
// tree does not report, in all frames of a session.
func loadClickable(ctx context.Context, c *cdpconn.Session, set map[cdp.BackendNodeID]bool) {
	// The full result is large, so decode only what is needed.
	var r struct {
		Documents []struct {
			Nodes struct {
				BackendNodeID []cdp.BackendNodeID `json:"backendNodeId"`
				IsClickable   struct {
					Index []int `json:"index"`
				} `json:"isClickable"`
			} `json:"nodes"`
		} `json:"documents"`
	}
	if c.Call(ctx, "DOMSnapshot.captureSnapshot", map[string]any{"computedStyles": []string{}}, &r) != nil {
		return
	}
	for _, d := range r.Documents {
		for _, i := range d.Nodes.IsClickable.Index {
			if i < len(d.Nodes.BackendNodeID) {
				set[d.Nodes.BackendNodeID[i]] = true
			}
		}
	}
}

func newDocument(f *frame, nodes []*accessibility.Node, clickable map[cdp.BackendNodeID]bool) *document {
	d := &document{
		f: f, ax: nodes, clickable: clickable,
		byID:     make(map[accessibility.NodeID]*accessibility.Node, len(nodes)),
		labels:   map[string]bool{},
		children: map[cdp.BackendNodeID]*document{},
	}
	for _, n := range nodes {
		d.byID[n.NodeID] = n
		if interactive[text(n.Role)] {
			d.labels[clean(text(n.Name))] = true
		}
	}
	return d
}

func (d *document) find(node cdp.BackendNodeID) accessibility.NodeID {
	for _, n := range d.ax {
		if n.BackendDOMNodeID == node {
			return n.NodeID
		}
	}
	return ""
}

// item is a line of the outline and what is nested under it.
type item struct {
	role     string // empty for plain text
	name     string
	text     string // plain text, or an element's only content
	attrs    []string
	key      nodeKey
	f        *frame // set if the item gets a ref
	children []*item
	apart    bool // a paragraph: do not join with neighbouring text
}

// scope is what the ancestors of a node already show.
type scope struct {
	name   string
	active bool // inside an interactive element
}

var interactive = set("button", "link", "textbox", "searchbox", "combobox", "listbox", "checkbox", "radio", "switch",
	"slider", "spinbutton", "tab", "menuitem", "menuitemcheckbox", "menuitemradio", "option", "treeitem",
	"DisclosureTriangle", "Date", "DateTime", "InputTime", "ColorWell")

// structural roles are worth a line even without a name.
var structural = set("heading", "list", "listitem", "table", "grid", "treegrid", "row", "cell", "gridcell", "columnheader",
	"rowheader", "dialog", "alertdialog", "alert", "status", "log", "navigation", "main", "banner", "contentinfo",
	"complementary", "search", "form", "article", "figure", "menu", "menubar", "toolbar", "tablist", "tabpanel", "tree",
	"radiogroup", "progressbar", "meter", "tooltip", "image", "Canvas", "Video", "Audio", "Iframe", "PluginObject", "EmbeddedObject")

// targets get refs besides interactive elements.
var targets = set("Iframe", "image", "Canvas", "Video", "Audio", "dialog", "alertdialog", "table", "grid", "figure", "PluginObject", "EmbeddedObject")

// containers take their accessible name from content that is shown anyway.
var containers = set("listitem", "row", "cell", "gridcell", "columnheader", "rowheader")

var noise = set("InlineTextBox", "ListMarker", "LineBreak")

var roleNames = map[string]string{
	"DisclosureTriangle": "button", "Date": "date", "DateTime": "datetime", "InputTime": "time", "ColorWell": "color",
	"PluginObject": "plugin", "EmbeddedObject": "plugin", "LabelText": "label",
}

func set(keys ...string) map[string]bool {
	m := map[string]bool{}
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// build converts a node; nodes that add nothing yield just their children.
func (d *document) build(id accessibility.NodeID, in scope) []*item {
	n := d.byID[id]
	if n == nil {
		return nil
	}
	role := text(n.Role)
	switch {
	case noise[role]:
		return nil
	case n.Ignored || role == "RootWebArea":
		return d.buildChildren(n, in)
	case role == "StaticText":
		s := clean(text(n.Name))
		if s == "" || strings.Contains(in.name, s) {
			return nil
		}
		return []*item{{text: s}}
	}

	p := props(n)
	name := clean(text(n.Name))
	it := &item{role: role, name: name, key: nodeKey{d.f.id, d.f.loader, n.BackendDOMNodeID}}
	focusable := p["focusable"] == "true"
	richText := p["editable"] == "richtext" && focusable
	if richText && !interactive[role] {
		it.role, role = "textbox", "textbox"
	}

	clicks := (focusable || d.clickable[n.BackendDOMNodeID]) && !interactive[role]
	if interactive[role] || targets[role] || clicks {
		it.f = d.f
	}
	it.attrs = d.attrs(n, role, p, richText)

	switch role {
	case "image":
		if in.name != "" && strings.Contains(in.name, name) || in.active && name == "" {
			return nil
		}
		return []*item{it}
	case "Iframe":
		if c := d.children[n.BackendDOMNodeID]; c != nil {
			it.attrs = append(it.attrs, "url="+shortURL(c.f.url, d.f.url))
			if len(c.ax) > 0 {
				it.children = tidy(c.build(c.ax[0].NodeID, scope{}))
			}
		}
		return []*item{it}
	case "Date", "DateTime", "InputTime", "ColorWell", "slider", "spinbutton":
		return []*item{it}
	case "textbox", "searchbox":
		if !richText {
			return []*item{it}
		}
	case "combobox":
		if o := d.options(n); o != "" {
			it.attrs = append(it.attrs, o)
			return []*item{it}
		}
	}

	inner := scope{active: in.active || interactive[role]}
	if interactive[role] || role == "heading" {
		inner.name = name // taken from the content, which needs no repeating
	} else if name == "" {
		inner.name = in.name
	}
	it.children = tidy(d.buildChildren(n, inner))
	if containers[role] && len(it.children) > 0 {
		it.name = ""
	}

	switch {
	case role == "LabelText":
		return d.label(it)
	case role == "paragraph" && !clicks:
		for _, c := range it.children {
			c.apart = true
		}
		return it.children
	case !interactive[role] && !structural[role]:
		switch {
		case clicks && usefulClickable(it.children) && (d.clickable[n.BackendDOMNodeID] || len(it.children) > 0):
			it.role = "clickable"
		case name != "":
			if role == "generic" {
				it.role = "group"
			}
		default:
			return it.children
		}
	}

	if len(it.children) == 1 {
		only := it.children[0]
		switch {
		case only.role == "":
			it.text, it.children = only.text, nil
		case containers[role] && role != "row" && it.f == nil && len(it.attrs) == 0:
			return []*item{only}
		}
	}
	if role == "row" {
		it.joinCells()
	}
	if it.name == "" && it.text == "" && it.f == nil && len(it.children) == 0 && len(it.attrs) == 0 && !containers[role] {
		return nil
	}
	return []*item{it}
}

func (d *document) buildChildren(n *accessibility.Node, in scope) []*item {
	var out []*item
	for _, c := range n.ChildIDs {
		out = append(out, d.build(c, in)...)
	}
	return out
}

// label drops a <label> that only repeats its control's name. The others may be
// the visible part of a control styled away by the page.
func (d *document) label(it *item) []*item {
	plain := !slices.ContainsFunc(it.children, func(c *item) bool { return c.role != "" })
	if plain && len(it.children) > 0 {
		var parts []string
		for _, c := range it.children {
			parts = append(parts, c.text)
		}
		it.name, it.children, it.f = strings.Join(parts, " "), nil, d.f
		if d.labels[it.name] {
			return nil
		}
		return []*item{it}
	}
	return slices.DeleteFunc(it.children, func(c *item) bool { return c.role == "" && d.labels[c.text] })
}

func usefulClickable(children []*item) bool {
	if len(children) == 1 && children[0].f != nil {
		return false
	}
	return count(children) <= maxClickable
}

func count(items []*item) int {
	n := len(items)
	for _, i := range items {
		n += count(i.children)
	}
	return n
}

// joinCells puts a row of plain cells on one line.
func (it *item) joinCells() {
	var parts []string
	for _, c := range it.children {
		if !containers[c.role] || c.f != nil || len(c.children) > 0 || len(c.attrs) > 0 {
			return
		}
		parts = append(parts, c.name+c.text)
	}
	if len(parts) > 0 {
		it.text, it.children = strings.Join(parts, " | "), nil
	}
}

// tidy joins neighbouring texts, which inline markup splits up.
func tidy(items []*item) []*item {
	var out []*item
	for _, it := range items {
		if n := len(out); n > 0 && it.role == "" && out[n-1].role == "" &&
			!it.apart && !out[n-1].apart && len(out[n-1].text) < maxTextRun {
			out[n-1].text += " " + it.text
			continue
		}
		out = append(out, it)
	}
	return out
}

// options lists the choices of a native <select>.
func (d *document) options(n *accessibility.Node) string {
	if len(n.ChildIDs) == 0 || d.byID[n.ChildIDs[0]] == nil || text(d.byID[n.ChildIDs[0]].Role) != "MenuListPopup" {
		return ""
	}
	var names []string
	var walk func(accessibility.NodeID)
	walk = func(id accessibility.NodeID) {
		c := d.byID[id]
		if c == nil {
			return
		}
		if text(c.Role) == "option" {
			names = append(names, clean(text(c.Name)))
			return
		}
		for _, k := range c.ChildIDs {
			walk(k)
		}
	}
	walk(n.ChildIDs[0])
	more := ""
	if extra := len(names) - maxOptions; extra > 0 {
		names, more = names[:maxOptions], fmt.Sprintf(" | … %d more", extra)
	}
	return "options=(" + strings.Join(names, " | ") + more + ")"
}

func (d *document) attrs(n *accessibility.Node, role string, p map[string]string, richText bool) []string {
	var out []string
	add := func(s string) { out = append(out, s) }
	if role == "heading" && p["level"] != "" {
		add("level=" + p["level"])
	}
	for _, k := range []string{"checked", "pressed"} {
		switch p[k] {
		case "true":
			add(k)
		case "mixed":
			add(k + "=mixed")
		}
	}
	switch p["expanded"] {
	case "true":
		add("expanded")
	case "false":
		add("collapsed")
	}
	for _, k := range []string{"selected", "focused", "disabled", "readonly", "required", "modal", "busy"} {
		if p[k] == "true" {
			add(k)
		}
	}
	if v := p["invalid"]; v != "" && v != "false" {
		add("invalid")
	}
	if v := clean(text(n.Value)); v != "" && !richText {
		if strings.Trim(v, "•") == "" {
			v = "•••" // a password; not even its length is anyone's business
		}
		if interactive[role] || role == "progressbar" || role == "meter" {
			add(`value="` + clip(v, maxName) + `"`)
		}
	}
	if role == "slider" {
		add("range=" + p["valuemin"] + ".." + p["valuemax"])
	}
	if role == "link" && p["url"] != "" && !strings.HasPrefix(p["url"], "javascript:") {
		add("url=" + shortURL(p["url"], d.f.url))
	}
	if v := clean(text(n.Description)); v != "" && v != clean(text(n.Name)) && interactive[role] {
		add(`description="` + clip(v, maxName) + `"`)
	}
	return out
}

func props(n *accessibility.Node) map[string]string {
	m := map[string]string{}
	for _, p := range n.Properties {
		m[string(p.Name)] = text(p.Value)
	}
	return m
}

// text returns an accessibility value as a string.
func text(v *accessibility.Value) string {
	if v == nil || len(v.Value) == 0 {
		return ""
	}
	var s string
	if jsonv2.Unmarshal(v.Value, &s) == nil {
		return s
	}
	return string(v.Value)
}

// clean collapses white space and drops icon font glyphs.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Co, r) || unicode.Is(unicode.Cf, r) && r != '\u200d' {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func clip(s string, n int) string {
	i := 0
	for at := range s {
		if i == n {
			return s[:at] + "…"
		}
		i++
	}
	return s
}

// shortURL drops the origin if it is the same as that of base.
func shortURL(u, base string) string {
	if i := strings.Index(base, "://"); i > 0 {
		origin := base
		if j := strings.IndexAny(base[i+3:], "/?#"); j >= 0 {
			origin = base[:i+3+j]
		}
		if rest, ok := strings.CutPrefix(u, origin); ok && strings.HasPrefix(rest, "/") {
			u = rest
		}
	}
	return clip(u, maxURL)
}

// line formats the item without its ref, which goes between the two parts.
func (it *item) line() (head, tail string) {
	if it.role == "" {
		return it.text, ""
	}
	head = it.role
	if s := roleNames[it.role]; s != "" {
		head = s
	}
	head = strings.ToLower(head)
	if it.name != "" {
		head += ` "` + clip(it.name, maxName) + `"`
	}
	for _, a := range it.attrs {
		tail += " " + a
	}
	if it.text != "" {
		tail += ": " + it.text
	}
	return head, tail
}

// prune keeps items that contain the text, and their ancestors.
func prune(items []*item, filter string) []*item {
	var out []*item
	for _, it := range items {
		it.children = prune(it.children, filter)
		head, tail := it.line()
		if len(it.children) > 0 || strings.Contains(strings.ToLower(head+tail), filter) {
			out = append(out, it)
		}
	}
	return out
}

// render prints the outline and assigns refs to the lines it prints.
func (t *Tab) render(frames []*frame, items []*item, filter string) string {
	if filter = strings.ToLower(clean(filter)); filter != "" {
		if items = prune(items, filter); len(items) == 0 {
			return fmt.Sprintf("Nothing on the page matches the filter %q.", filter)
		}
	}
	if len(items) == 0 {
		return "The page is empty."
	}

	// Same lock order as in Settle.
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	loaders := map[cdp.FrameID]cdp.LoaderID{}
	for _, f := range frames {
		loaders[f.id] = f.loader
	}
	names := make(map[nodeKey]string, len(t.refs))
	for name, r := range t.refs {
		if loaders[r.frame] != r.loader {
			delete(t.refs, name)
			continue
		}
		names[r.nodeKey] = name
	}

	var b strings.Builder
	size, cut := 0, 0
	var write func([]*item, int)
	write = func(items []*item, depth int) {
		for _, it := range items {
			if cut > 0 {
				cut += 1 + count(it.children)
				continue
			}
			head, tail := it.line()
			line := strings.Repeat("  ", depth) + "- " + head
			if it.f != nil && it.key.node != 0 {
				name := names[it.key]
				if name == "" {
					t.s.nextRef++
					name = fmt.Sprintf("e%d", t.s.nextRef)
					names[it.key] = name
				}
				t.refs[name] = ref{it.key, it.f}
				line += " [" + name + "]"
			}
			line += tail + "\n"
			n := len([]rune(line))
			if size+n > maxSnapshot {
				if size == 0 {
					line, n = clip(line, maxSnapshot)+"\n", maxSnapshot
				} else {
					cut = 1 + count(it.children)
					continue
				}
			}
			size += n
			b.WriteString(line)
			write(it.children, depth+1)
		}
	}
	write(items, 0)
	if cut > 0 {
		fmt.Fprintf(&b, "[Snapshot cut at %d characters: %d more lines not shown. Use filter to find specific text, or ref to look inside one element.]\n", maxSnapshot, cut)
	}
	return b.String()
}

// Shadow roots are searched separately because innerText leaves them out.
const containsJS = `(query) => {
	if (!document.body || !innerWidth) return false;
	const has = (el) => (el.innerText || "").replace(/\s+/g, " ").toLowerCase().includes(query);
	const search = (root) => {
		for (const el of root.querySelectorAll("*")) {
			if (!el.shadowRoot) continue;
			for (const c of el.shadowRoot.children) if (c.localName !== "style" && c.checkVisibility() && has(c)) return true;
			if (search(el.shadowRoot)) return true;
		}
		return false;
	};
	return has(document.body) || search(document);
}`

// ContainsText reports whether visible text appears in any frame. Case and
// white space do not matter. Closed shadow roots are not searched.
func (t *Tab) ContainsText(ctx context.Context, text string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	query, err := jsonv2.Marshal(strings.ToLower(strings.Join(strings.Fields(text), " ")))
	if err != nil {
		return false, err
	}
	frames, err := t.loadFrames(ctx)
	if err != nil {
		return false, err
	}
	found, errs := make([]bool, len(frames)), make([]error, len(frames))
	var wg sync.WaitGroup
	for i, f := range frames {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, frameTimeout)
			defer cancel()
			world, err := f.world(ctx)
			if err != nil {
				errs[i] = err
				return
			}
			r, err := cdp.Call(ctx, f.session, runtime.Evaluate, runtime.EvaluateParams{
				Expression: "(" + containsJS + ")(" + string(query) + ")", ContextID: world, ReturnByValue: on(),
			})
			errs[i] = err
			found[i] = err == nil && string(r.Result.Value) == "true"
		})
	}
	wg.Wait()
	if slices.Contains(found, true) {
		return true, nil
	}
	return false, errs[0]
}
