package mcpserver

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/denysvitali/browser-mcp/internal/browser"
)

const (
	maxURL           = 500
	maxText          = 200
	maxDialog        = 1000
	maxListDownloads = 3
)

// formatState renders what an agent needs after an action, in few tokens.
// Text chosen by the page is quoted so that it cannot pose as another line.
func formatState(st browser.State) string {
	var b strings.Builder
	if len(st.Tabs) == 0 {
		b.WriteString("No open tab; the next action opens a blank one.\n")
	} else {
		fmt.Fprintf(&b, "URL: %s\nTitle: %q\n", cut(st.URL, maxURL), cut(st.Title, maxText))
	}
	if st.Status != 0 {
		fmt.Fprintf(&b, "HTTP status: %d %s\n", st.Status, http.StatusText(st.Status))
	}
	if st.Loading {
		b.WriteString("Still loading.\n")
	}
	if d := st.Dialog; d != nil {
		fmt.Fprintf(&b, "Open %s dialog, blocking the page until handle_dialog: %q", d.Type, cut(d.Message, maxDialog))
		if d.Default != "" {
			fmt.Fprintf(&b, " (default %q)", cut(d.Default, maxText))
		}
		b.WriteByte('\n')
	}
	if st.HumanControl {
		b.WriteString("A human is controlling this session; actions are refused until they finish.\n")
	}
	if len(st.Tabs) > 1 {
		b.WriteString(formatTabs(st.Tabs))
	}
	// Older ones were reported before.
	ds := slices.DeleteFunc(slices.Clone(st.Downloads), func(d browser.Download) bool { return !d.Recent && d.State != "inProgress" })
	if n := len(ds) - maxListDownloads; n > 0 {
		fmt.Fprintf(&b, "%d more downloads, see downloads.\n", n)
		ds = ds[n:]
	}
	for _, d := range ds {
		b.WriteString(downloadLine(d) + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func formatTabs(tabs []browser.TabInfo) string {
	var b strings.Builder
	b.WriteString("Tabs:\n")
	for _, t := range tabs {
		active := ""
		if t.Active {
			active = " (active)"
		}
		fmt.Fprintf(&b, "- %s%s %q %s\n", t.ID, active, cut(t.Title, maxText/2), cut(t.URL, maxText))
	}
	return b.String()
}

func downloadLine(d browser.Download) string {
	state := d.State
	switch {
	case d.Error != "":
		state = "failed, " + d.Error
	case d.State == "inProgress" && d.Total > 0:
		state = fmt.Sprintf("in progress, %s of %s", size(d.Received), size(d.Total))
	case d.State == "inProgress":
		state = fmt.Sprintf("in progress, %s so far", size(d.Received))
	case d.State == "completed":
		state = "completed, " + size(d.Received)
	}
	return fmt.Sprintf("Download %q: %s", cut(d.Name, maxText), state)
}

func size(n int64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1f kB", float64(n)/1e3)
	}
	return fmt.Sprintf("%d B", n)
}

// cut shortens s to about n bytes without splitting a character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
