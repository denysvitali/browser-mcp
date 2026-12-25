package browser

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"

	"github.com/denysvitali/browser-mcp/internal/cdpconn"
)

const (
	maxSnapshot  = 30_000 // characters per part
	maxName      = 500
	maxContext   = 12   // lines shown around a filter match
	maxGroupName = 150  // longer names of groups just repeat their content
	maxImages    = 12   // in a row; charts can have hundreds
	maxMultiline = 5000 // of a text area
	maxURL       = 80
	maxTextRun   = 500 // neighbouring texts are joined until a line is this long
	maxOptions   = 15
	maxClickable = 10 // lines inside a clickable generic; larger ones only delegate events
)

// SnapshotOptions narrows a snapshot.
type SnapshotOptions struct {
	Filter string // keep only lines containing this text, with their ancestors
	Ref    string // start at this element
	Part   int    // which part of a long snapshot, from 1; 0 means 1
}

// Snapshot describes the page as an indented outline with element refs.
func (t *Tab) Snapshot(ctx context.Context, opt SnapshotOptions) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, actionTimeout/2)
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
			doc.full = true
			root = doc.find(start.node)
		}
		if root == "" {
			return "", fmt.Errorf("%s is hidden, so there is nothing to describe", start.name)
		}
	} else if len(doc.ax) > 0 {
		root = doc.ax[0].NodeID
	}
	items := tidy(doc.build(root, scope{}))
	if start != nil && len(items) == 1 && items[0].url != "" {
		items[0].full = true
	}
	out, err := t.render(frames, items, opt)
	if m, merr := cdp.Call(ctx, t.cdp, page.GetLayoutMetrics, cdp.Empty{}); err == nil && merr == nil && start == nil && opt.Filter == "" && opt.Part <= 1 {
		if top, height, all := int(m.CSSVisualViewport.PageY), int(m.CSSVisualViewport.ClientHeight), int(m.CSSContentSize.Height); all > height+10 {
			out = fmt.Sprintf("[The viewport shows %d-%d of %d px; more may load when scrolling.]\n%s", top, top+height, all, out)
		}
	}
	if err == nil && frames[0].pdf {
		out = "This is a PDF in Chromium's viewer, which does not expose the text. Read it with screenshot, moving with scroll or the page number field, or click the viewer's Download button and use downloads.\n" + out
	}
	return out, err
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
	f        *frame
	ax       []*accessibility.Node
	byID     map[accessibility.NodeID]*accessibility.Node
	labels   map[string]bool // names of form controls, whose labels need no repeating
	hints    map[cdp.BackendNodeID]hint
	children map[cdp.BackendNodeID]*document // by iframe element
	full     bool                            // do not shorten the text of fields
}

// loadDocs fetches all frames' trees. Only the top frame is required.
func loadDocs(ctx context.Context, frames []*frame) (map[cdp.FrameID]*document, error) {
	docs := make([]*document, len(frames))
	hints := map[*cdpconn.Session]map[cdp.BackendNodeID]hint{}
	var mu sync.Mutex
	var topErr error
	var wg sync.WaitGroup
	for i, f := range frames {
		if hints[f.session] == nil {
			set := map[cdp.BackendNodeID]hint{}
			hints[f.session] = set
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(ctx, frameTimeout)
				defer cancel()
				loadHints(ctx, f.session, set)
			})
		}
		set := hints[f.session]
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

// hint is what the accessibility tree does not tell about a node.
type hint struct {
	clicks  bool   // has a click listener, or looks clickable by its cursor
	drags   bool   // can be dragged, or looks like it by its cursor
	display string // CSS display
	sort    string // aria-sort
}

// block reports whether the node starts a new line.
func (h hint) block() bool {
	return h.display != "" && !strings.HasPrefix(h.display, "inline") && h.display != "contents"
}

// loadHints collects the hints of all frames of a session.
func loadHints(ctx context.Context, c *cdpconn.Session, hints map[cdp.BackendNodeID]hint) {
	// The full result is large, so decode only what is needed.
	var r struct {
		Strings   []string `json:"strings"`
		Documents []struct {
			Nodes struct {
				ParentIndex   []int               `json:"parentIndex"`
				BackendNodeID []cdp.BackendNodeID `json:"backendNodeId"`
				Attributes    [][]int             `json:"attributes"` // names and values alternate
				IsClickable   struct {
					Index []int `json:"index"`
				} `json:"isClickable"`
			} `json:"nodes"`
			Layout struct {
				NodeIndex []int   `json:"nodeIndex"`
				Styles    [][]int `json:"styles"`
			} `json:"layout"`
		} `json:"documents"`
	}
	if c.Call(ctx, "DOMSnapshot.captureSnapshot", map[string]any{"computedStyles": []string{"display", "cursor"}}, &r) != nil {
		return
	}
	str := func(i int) string {
		if i < 0 || i >= len(r.Strings) {
			return ""
		}
		return r.Strings[i]
	}
	for _, d := range r.Documents {
		n := d.Nodes
		all, cursors := make([]hint, len(n.BackendNodeID)), make([]string, len(n.BackendNodeID))
		for i, at := range d.Layout.NodeIndex {
			if at < len(all) && i < len(d.Layout.Styles) && len(d.Layout.Styles[i]) == 2 {
				all[at].display, cursors[at] = str(d.Layout.Styles[i][0]), str(d.Layout.Styles[i][1])
			}
		}
		for i := range all {
			// The cursor is inherited; the outermost element that sets it matters.
			if i < len(n.ParentIndex) && n.ParentIndex[i] >= 0 && cursors[n.ParentIndex[i]] != cursors[i] {
				switch c := cursors[i]; {
				case c == "pointer":
					all[i].clicks = true
				case c == "grab" || c == "move" || strings.HasSuffix(c, "-resize"):
					all[i].drags = true
				}
			}
			if i >= len(n.Attributes) {
				continue
			}
			for a := n.Attributes[i]; len(a) >= 2; a = a[2:] {
				switch str(a[0]) {
				case "draggable":
					all[i].drags = all[i].drags || str(a[1]) == "true"
				case "aria-sort":
					all[i].sort = str(a[1])
				}
			}
		}
		for _, i := range n.IsClickable.Index {
			if i < len(all) {
				all[i].clicks = true
			}
		}
		for i, h := range all {
			if h != (hint{}) {
				hints[n.BackendNodeID[i]] = h
			}
		}
	}
}

func newDocument(f *frame, nodes []*accessibility.Node, hints map[cdp.BackendNodeID]hint) *document {
	d := &document{
		f: f, ax: nodes, hints: hints,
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
	url      string  // of a link
	full     bool    // show all of url
	parts    []*item // texts and links that share this line; role and text are empty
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
	if role == "IframePresentational" { // role=presentation, which reCAPTCHA uses
		role = "Iframe"
	}
	hint := d.hints[n.BackendDOMNodeID]
	switch {
	case noise[role]:
		if role == "LineBreak" {
			return []*item{{text: " "}}
		}
		return nil
	case strings.HasPrefix(role, "LayoutTable"):
		return separate(tidy(d.buildChildren(n, in)), hintBlock)
	case role == "RootWebArea", n.Ignored && !hint.drags:
		return separate(tidy(d.buildChildren(n, in)), hint)
	case role == "StaticText":
		s := cleanText(text(n.Name))
		if s == "" || strings.TrimSpace(s) != "" && strings.Contains(in.name, strings.TrimSpace(s)) {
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

	clicks := (focusable || hint.clicks || hint.drags) && !interactive[role]
	if interactive[role] || targets[role] || clicks {
		it.f = d.f
	}
	it.attrs = d.attrs(n, role, p, richText)
	if hint.sort == "ascending" || hint.sort == "descending" {
		it.attrs = append(it.attrs, "sorted="+hint.sort)
	}
	if role == "link" && !strings.HasPrefix(p["url"], "javascript:") {
		it.url = p["url"]
	}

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
	it.children = d.buildChildren(n, inner)
	if containers[role] {
		for _, c := range it.children { // short enough to read on one line
			if c.apart && c.role == "" {
				c.apart, c.text = false, " "+c.text+" "
			}
		}
	}
	it.children = tidy(it.children)
	if len(it.children) > 0 && (containers[role] || !interactive[role] && len(name) > maxGroupName) {
		it.name = ""
	}

	switch {
	case role == "LabelText":
		return d.label(it)
	case role == "paragraph" && !clicks:
		return separate(it.children, hintBlock)
	case !interactive[role] && !structural[role]:
		switch {
		case hint.drags && usefulClickable(it.children):
			it.role = "draggable"
		case in.active && !focusable && name == "" && len(it.children) == 0: // decorates a control
			return nil
		case clicks && usefulClickable(it.children):
			it.role = "clickable"
		case name != "":
			if role == "generic" {
				it.role = "group"
			}
		default:
			return separate(it.children, hint)
		}
	}

	if len(it.children) == 1 {
		only := it.children[0]
		switch {
		case only.role == "" && len(only.parts) == 0:
			if it.children = nil; strings.TrimSpace(only.text) != it.name {
				it.text = only.text
			}
		case only.role == "" && it.f == nil && len(it.attrs) == 0 && it.name == "":
			it.parts, it.children = only.parts, nil
		case role == "link" && only.role == "heading" && only.name == name && len(only.children) == 0:
			it.attrs, it.children = append(it.attrs, "heading"), nil
		case role == "heading" && only.role == "link" && only.name == name:
			only.attrs = append(only.attrs, "heading")
			return []*item{only}
		case containers[role] && role != "row" && it.f == nil && len(it.attrs) == 0:
			return []*item{only}
		}
	}
	if role == "row" {
		it.joinCells()
	}
	if it.name == "" && it.text == "" && it.f == nil && len(it.children)+len(it.parts) == 0 && len(it.attrs) == 0 && role != "cell" && role != "gridcell" {
		return nil
	}
	return []*item{it}
}

var hintBlock = hint{display: "block"}

// separate keeps the content of blocks from running into their neighbours.
func separate(items []*item, h hint) []*item {
	for _, it := range items {
		switch {
		case it.role != "" && !it.inlineLink():
		case h.block():
			it.apart = true
		case h.display == "inline-block" || h.display == "inline-flex":
			if it.role == "" && len(it.parts) == 0 {
				it.text = " " + it.text + " "
			}
		}
	}
	return items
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
			parts = append(parts, c.line(noRef))
		}
		it.name, it.children, it.f = clean(strings.Join(parts, " ")), nil, d.f
		if d.labels[it.name] {
			return nil
		}
		return []*item{it}
	}
	return slices.DeleteFunc(it.children, func(c *item) bool { return c.role == "" && d.labels[clean(c.text)] })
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
	var parts []*item
	filled := false
	for i, c := range it.children {
		inline := []*item{c}
		if containers[c.role] {
			if c.f != nil || len(c.children) > 0 || len(c.attrs) > 0 {
				it.dropEmptyCells()
				return
			}
			if inline = c.parts; inline == nil {
				inline = []*item{{text: strings.TrimSpace(c.name + c.text)}}
			}
		} else if !c.inlineLink() {
			it.dropEmptyCells()
			return
		}
		if i > 0 && filled {
			parts = append(parts, &item{text: " | "})
		}
		for _, p := range inline {
			filled = filled || p.role != "" || p.text != ""
		}
		parts = append(parts, inline...)
	}
	if it.children = nil; filled {
		it.parts = parts
	}
}

func (it *item) dropEmptyCells() {
	it.children = slices.DeleteFunc(it.children, func(c *item) bool {
		return containers[c.role] && c.name+c.text == "" && c.f == nil && len(c.children)+len(c.parts)+len(c.attrs) == 0
	})
}

// inlineLink reports whether the item is a link that fits into running text.
func (it *item) inlineLink() bool {
	return it.role == "link" && it.name != "" && it.text == "" && len(it.children)+len(it.attrs) == 0
}

func (it *item) size() int {
	n := len(it.text) + len(it.name)
	for _, p := range it.parts {
		n += p.size()
	}
	return n
}

// tidy joins neighbouring texts, which inline markup splits up, and the links
// among them. Links without prose around them, as in menus, keep their lines.
func tidy(items []*item) []*item {
	var out []*item
	images := 0
	for i := 0; i < len(items); {
		if items[i].role != "image" {
			images = 0
		} else if images++; images > maxImages {
			n := i
			for i < len(items) && items[i].role == "image" {
				i++
			}
			out = append(out, &item{text: fmt.Sprintf("… %d more images", i-n), apart: true})
			continue
		}
		var run []*item
		size, prose := 0, false
		for ; i < len(items); i++ {
			it := items[i]
			if it.role != "" && !it.inlineLink() || len(run) > 0 && (it.apart || run[len(run)-1].apart || size >= maxTextRun) {
				break
			}
			size += it.size()
			prose = prose || it.role == "" && (len(it.parts) > 0 || strings.Trim(it.text, "|·•/-–—,>» \n") != "")
			run = append(run, it)
		}
		blank := !slices.ContainsFunc(run, func(it *item) bool { return it.role != "" || len(it.parts) > 0 || strings.TrimSpace(it.text) != "" })
		switch {
		case len(run) == 0:
			out = append(out, items[i])
			i++
		case blank: // may still separate its neighbours one level up
			if len(items) == len(run) {
				out = append(out, &item{text: " "})
			}
		case len(run) == 1 || !prose:
			out = append(out, run...)
		default:
			out = append(out, join(run))
		}
	}
	return out
}

// join makes one line of texts and links.
func join(run []*item) *item {
	line := &item{apart: run[0].apart || run[len(run)-1].apart}
	for _, it := range run {
		parts := it.parts
		if len(parts) == 0 {
			parts = []*item{it}
		}
		for _, p := range parts {
			if n := len(line.parts); n > 0 && p.role == "" && line.parts[n-1].role == "" {
				line.parts[n-1] = &item{text: line.parts[n-1].text + p.text}
				continue
			}
			line.parts = append(line.parts, p)
		}
	}
	if len(line.parts) == 1 && line.parts[0].role == "" {
		line.text, line.parts = line.parts[0].text, nil
	}
	return line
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
	v, limit := clean(text(n.Value)), maxName
	if p["multiline"] == "true" {
		v, limit = strings.ReplaceAll(strings.TrimRightFunc(strings.TrimLeft(text(n.Value), "\n"), unicode.IsSpace), "\n", `\n`), maxMultiline
	}
	if d.full {
		limit = maxSnapshot
	}
	if v != "" && !richText {
		if strings.Trim(v, "•") == "" {
			v = "•••" // a password; not even its length is anyone's business
		}
		if interactive[role] || role == "progressbar" || role == "meter" {
			add(`value="` + clip(v, limit) + `"`)
		}
	}
	if role == "slider" {
		add("range=" + p["valuemin"] + ".." + p["valuemax"])
	}
	name := clean(text(n.Name))
	if v := clean(text(n.Description)); v != "" && v != name && interactive[role] && (role != "link" || name == "") {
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
func clean(s string) string { return strings.Join(strings.Fields(dropGlyphs(s)), " ") }

func dropGlyphs(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Co, r) || unicode.Is(unicode.Cf, r) && r != '\u200d' {
			return -1
		}
		return r
	}, s)
}

// cleanText is clean for a run of text, whose ends tell whether it touches its
// neighbours. Chromium keeps line breaks only where they are visible, as in
// <pre>, and then the other white space matters as well.
func cleanText(s string) string {
	s = dropGlyphs(s)
	if strings.Contains(s, "\n") {
		return strings.ReplaceAll(s, "\u00a0", " ")
	}
	c := strings.Join(strings.Fields(s), " ")
	if c == "" {
		if s == "" {
			return ""
		}
		return " "
	}
	if first, _ := utf8.DecodeRuneInString(s); unicode.IsSpace(first) {
		c = " " + c
	}
	if last, _ := utf8.DecodeLastRuneInString(s); unicode.IsSpace(last) {
		c += " "
	}
	return c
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

// shortURL makes a link's target recognisable in few characters: it drops the
// parts shared with base, and a long query, which is mostly tracking.
func shortURL(u, base string) string {
	base, _, _ = strings.Cut(base, "#")
	if rest, ok := strings.CutPrefix(u, base); ok && strings.HasPrefix(rest, "#") {
		return clip(rest, maxURL)
	}
	if i := strings.Index(base, "://"); i > 0 {
		origin := base
		if j := strings.IndexAny(base[i+3:], "/?"); j >= 0 {
			origin = base[:i+3+j]
		}
		if rest, ok := strings.CutPrefix(u, origin); ok && strings.HasPrefix(rest, "/") {
			u = rest
		}
	}
	if i := strings.IndexByte(u, '?'); i >= 0 && len(u) > maxURL {
		u = clip(u[:i], maxURL-2) + "?…"
	}
	return clip(u, maxURL)
}

// line formats the item. ref names the refs of the item and its parts.
func (it *item) line(ref func(*item) string) string {
	var b, body strings.Builder
	if it.role != "" {
		role := it.role
		if s := roleNames[role]; s != "" {
			role = s
		}
		b.WriteString(strings.ToLower(role))
		if it.name != "" {
			b.WriteString(` "` + clip(it.name, maxName) + `"`)
		}
		if name := ref(it); name != "" {
			b.WriteString(" [" + name + "]")
		}
		for _, a := range it.attrs {
			b.WriteString(" " + a)
		}
		if it.full {
			b.WriteString(" url=" + it.url)
		} else if it.url != "" {
			b.WriteString(" url=" + shortURL(it.url, it.f.url))
		}
	}
	body.WriteString(it.text)
	for i, p := range it.parts {
		if p.role == "" {
			body.WriteString(p.text)
			continue
		}
		if i > 0 && it.parts[i-1].role != "" {
			body.WriteByte(' ')
		}
		body.WriteString("[" + clip(p.name, maxName) + "][" + ref(p) + "]")
	}
	text := tidyLine(body.String()) // not the rest, as values keep their indentation
	if b.Len() > 0 && text != "" {
		b.WriteString(": ")
	}
	return b.String() + text
}

// tidyLine removes doubled spaces, except in preformatted text.
func tidyLine(s string) string {
	if !strings.Contains(s, "\n") {
		return strings.Join(strings.Fields(s), " ")
	}
	lines := strings.Split(strings.Trim(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
	}
	return strings.Join(lines, "\n")
}

func noRef(*item) string { return "" }

// prune keeps items that contain the text, with enough around them to make
// sense: their ancestors, the rest of a short row or list item, and what follows
// a heading.
func prune(items []*item, filter string) []*item {
	var out []*item
	follow := 0
	for _, it := range items {
		whole := it.children
		matches := strings.Contains(strings.ToLower(it.line(noRef)), filter)
		it.children = prune(it.children, filter)
		switch {
		case len(it.children) > 0 && (it.role == "row" || it.role == "listitem") && count(whole) <= maxContext:
			it.children = whole
		case matches && it.role == "heading":
			follow = maxContext
		case matches && it.role != "row" && it.role != "listitem":
			follow = max(follow, 3) // such as the price below a product's name
		case matches || len(it.children) > 0:
		case follow > 0 && it.role != "heading" && 1+count(whole) <= follow:
			it.children = whole
			follow -= 1 + count(whole)
		default:
			follow = 0
			continue
		}
		out = append(out, it)
	}
	return out
}

// render prints one part of the outline and assigns refs to its lines.
func (t *Tab) render(frames []*frame, items []*item, opt SnapshotOptions) (string, error) {
	if filter := strings.ToLower(clean(opt.Filter)); filter != "" {
		if items = prune(items, filter); len(items) == 0 {
			return fmt.Sprintf("Nothing on the page matches the filter %q.", filter), nil
		}
	}
	items = slices.DeleteFunc(items, func(it *item) bool { return it.role == "" && it.line(noRef) == "" })
	if len(items) == 0 {
		return "There is no readable content: the page is blank, still rendering, or drawn as pixels. Try wait_for or screenshot.", nil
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
	assign := func(it *item) string {
		if it.f == nil || it.key.node == 0 {
			return ""
		}
		name := names[it.key]
		if name == "" {
			t.s.nextRef++
			name = fmt.Sprintf("e%d", t.s.nextRef)
			names[it.key] = name
		}
		t.refs[name] = ref{it.key, it.f}
		return name
	}
	// Stands in for refs when measuring, so that parts split the same way
	// whether or not their refs were assigned before.
	measure := func(*item) string { return "e0000" }

	want := max(opt.Part, 1)
	var b strings.Builder
	part, size := 1, 0
	var write func([]*item, int)
	write = func(items []*item, depth int) {
		for _, it := range items {
			margin := strings.Repeat("  ", depth)
			line := func(ref func(*item) string) string {
				return margin + "- " + strings.ReplaceAll(it.line(ref), "\n", "\n"+margin+"  ")
			}
			n := utf8.RuneCountInString(line(measure)) + 1
			if size > 0 && size+n > maxSnapshot {
				part, size = part+1, 0
			}
			size += n
			if part == want {
				b.WriteString(clip(line(assign), maxSnapshot) + "\n")
			}
			write(it.children, depth+1)
		}
	}
	write(items, 0)
	switch {
	case want > part:
		return "", fmt.Errorf("the snapshot has only %d part(s)", part)
	case want < part:
		fmt.Fprintf(&b, "[Part %d of %d. Pass part=%d for more, filter to find specific text, or ref to look inside one element.]\n", want, part, want+1)
	case part > 1:
		fmt.Fprintf(&b, "[Part %d of %d, the last.]\n", want, part)
	}
	return b.String(), nil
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
