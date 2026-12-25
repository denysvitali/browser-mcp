package browser

import (
	"context"
	"errors"
)

var errTODO = errors.New("not implemented")

type ref struct{}

// SnapshotOptions narrows a snapshot.
type SnapshotOptions struct {
	Filter string // keep only lines containing this text, with their ancestors
	Ref    string // start at this element
}

// Snapshot describes the page as an indented outline with element refs.
func (t *Tab) Snapshot(ctx context.Context, opt SnapshotOptions) (string, error) { return "", errTODO }

// ContainsText reports whether visible text appears in any frame.
func (t *Tab) ContainsText(ctx context.Context, text string) (bool, error) { return false, errTODO }
