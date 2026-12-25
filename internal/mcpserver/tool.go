package mcpserver

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// addTool registers a tool whose results are unstructured content.
func addTool[In any](srv *mcp.Server, t mcp.Tool, fn func(context.Context, In) (*mcp.CallToolResult, error)) {
	t.InputSchema = inputSchema[In]()
	mcp.AddTool(srv, &t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		r, err := fn(ctx, in)
		return r, nil, err
	})
}

// inputSchema infers a schema, taking allowed values from `enum:"a,b"` tags.
// Pointers only mark optional fields here, so null is not offered for them.
func inputSchema[In any]() *jsonschema.Schema {
	s, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err)
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[In]()) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		p := s.Properties[name]
		if p == nil {
			continue
		}
		if i := slices.Index(p.Types, "null"); i >= 0 && len(p.Types) == 2 {
			p.Type, p.Types = p.Types[1-i], nil
		}
		if enum := f.Tag.Get("enum"); enum != "" {
			for v := range strings.SplitSeq(enum, ",") {
				p.Enum = append(p.Enum, v)
			}
		}
	}
	return s
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// Annotations. Everything that acts on a page may have lasting effects there.
func readOnly() *mcp.ToolAnnotations { return &mcp.ToolAnnotations{ReadOnlyHint: true} }

func changes(destructive, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: idempotent}
}
