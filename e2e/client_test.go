// Package e2e tests a running browser-mcp server through its MCP interface.
// The tests are skipped unless E2E_URL names the server, such as
// http://127.0.0.1:8080. See run-container.sh for the settings they need.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// browser is one browser session, driven like an agent would.
type browser struct {
	t   *testing.T
	mcp *mcp.ClientSession
	id  string
}

func open(t *testing.T) *browser {
	t.Helper()
	base := os.Getenv("E2E_URL")
	if base == "" {
		t.Skip("E2E_URL is not set")
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	conn, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: base + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{t: t, mcp: conn}
	b.id = strings.TrimPrefix(b.call("session_create", args{"name": t.Name()}), "session_id: ")
	t.Cleanup(func() {
		// t.Context is already cancelled here.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := b.do(ctx, "session_close", nil); err != nil {
			t.Error(err)
		}
		conn.Close()
	})
	return b
}

type args map[string]any

func (b *browser) do(ctx context.Context, tool string, a args) (*mcp.CallToolResult, error) {
	all := args{}
	for k, v := range a {
		all[k] = v
	}
	if b.id != "" {
		all["session_id"] = b.id
	}
	r, err := b.mcp.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: all})
	if err != nil {
		return nil, fmt.Errorf("%s %v: %w", tool, a, err)
	}
	if r.IsError {
		return nil, fmt.Errorf("%s %v: %s", tool, a, textOf(r))
	}
	return r, nil
}

func textOf(r *mcp.CallToolResult) string {
	var parts []string
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// try calls a tool and returns its text or the tool's error.
func (b *browser) try(tool string, a args) (string, error) {
	r, err := b.do(b.t.Context(), tool, a)
	if err != nil {
		return "", err
	}
	return textOf(r), nil
}

func (b *browser) call(tool string, a args) string {
	b.t.Helper()
	out, err := b.try(tool, a)
	if err != nil {
		b.t.Fatal(err)
	}
	return out
}

// snapshot returns all parts of the page's outline.
func (b *browser) snapshot() string {
	b.t.Helper()
	out := b.call("snapshot", nil)
	for part, restarts := 2, 0; strings.Contains(out, fmt.Sprintf("Pass part=%d for more", part)); part++ {
		more, err := b.try("snapshot", args{"part": part})
		if err != nil {
			// A live page may have become shorter since the previous part.
			if restarts++; restarts > 3 || !strings.Contains(err.Error(), "the snapshot has only") {
				b.t.Fatal(err)
			}
			out, part = b.call("snapshot", nil), 1
			continue
		}
		out += "\n" + more
	}
	return out
}

// element is a snapshot line that carries a ref.
type element struct{ role, name, ref, line string }

var elementLine = regexp.MustCompile(`^\s*- (\S+)(?: "(.*?)")? \[(e\d+)\]`)

func elements(snapshot string) []element {
	var out []element
	for line := range strings.Lines(snapshot) {
		if m := elementLine.FindStringSubmatch(line); m != nil {
			out = append(out, element{role: m[1], name: m[2], ref: m[3], line: strings.TrimSpace(line)})
		}
	}
	return out
}

// find returns the first element of a role whose name matches the pattern.
func find(snapshot, role, name string) (element, bool) {
	re := regexp.MustCompile(`(?i)` + name)
	for _, e := range elements(snapshot) {
		if e.role == role && re.MatchString(e.name) {
			return e, true
		}
	}
	return element{}, false
}

func (b *browser) ref(role, name string) string {
	b.t.Helper()
	snap := b.snapshot()
	e, ok := find(snap, role, name)
	if !ok {
		b.t.Fatalf("no %s %q in:\n%s", role, name, snap)
	}
	return e.ref
}

func (b *browser) click(role, name string) string {
	b.t.Helper()
	return b.call("click", args{"ref": b.ref(role, name)})
}

func (b *browser) screenshot(path string) {
	b.t.Helper()
	r, err := b.do(b.t.Context(), "screenshot", nil)
	if err != nil {
		b.t.Log(err)
		return
	}
	for _, c := range r.Content {
		if img, ok := c.(*mcp.ImageContent); ok {
			decoded, _, err := image.Decode(bytes.NewReader(img.Data))
			if err != nil {
				b.t.Fatal(err)
			}
			var out bytes.Buffer
			png.Encode(&out, decoded)
			if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
				b.t.Error(err)
			}
			b.t.Log("saved ", path)
		}
	}
}

var downloadURL = regexp.MustCompile(`(?m)^\s*url: (\S+)$`)

// fetchDownload gets the session's only completed file from the server.
func (b *browser) fetchDownload() []byte {
	b.t.Helper()
	list := b.call("downloads", nil)
	urls := downloadURL.FindAllStringSubmatch(list, -1)
	if len(urls) != 1 {
		b.t.Fatalf("want one completed download, got:\n%s", list)
	}
	return b.get(urls[0][1])
}

func (b *browser) get(url string) []byte {
	b.t.Helper()
	req, _ := http.NewRequestWithContext(b.t.Context(), http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		b.t.Fatalf("GET %s: %s, %v", url, resp.Status, err)
	}
	return body
}
