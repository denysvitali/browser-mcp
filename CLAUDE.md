# browser-mcp

Go MCP server (streamable HTTP) that drives one Chromium over CDP. User docs and
configuration are in README.md; keep both files brief and current.

## Layout

- `cmd/browser-mcp`: environment config, wiring, shutdown
- `internal/cdpconn`: CDP over the debugging pipe, one session per tab or cross-origin iframe
- `internal/browser`: Chromium process, sessions, tabs, snapshots, input, screencast
- `internal/egress`: the filtering proxy, Chromium's only way out
- `internal/mcpserver`: tools, client identity, download endpoint
- `internal/web`: human UI, embedded static files without a build step
- `e2e`: tests through MCP against a running server; `-run Live` visits real sites

## Rules

- Every tool resolves its session through `Manager.Get(owner, id)`. `Lookup` and `All` ignore ownership and are for the UI only.
- Page actions go through `Session.Do` (exclusive, refused during human control) or `Session.Observe` (read-only). Details passed to them are logged, so never include typed text.
- An open JavaScript dialog or a crashed renderer blocks most CDP calls; `Tab.guard` interrupts actions then.
- After an action, `Tab.Settle` waits for the new document and briefly for its scripts, never for all resources.
- Snapshots must stay short and readable. Reduce what trips up agents on real sites to a case in `realworld_test.go`.
- Never set `NativeVirtualKeyCode` on key events: Chromium then runs its own shortcuts, which can open `chrome://` pages.
- Page content is hostile: quote it in tool output, use `textContent` in the UI.
- Chromium runs headed on a private Xvfb display that outlives its crashes; real sites block headless, which saves no memory either.
- Hiding automation from sites is fine; prefer Chromium flags to injected scripts, which pages can detect. No captcha-solving services, and no tool that asks a human.
- Saved profiles hold logins: only for clients identified by header, never by IP. A session that did not load its profile must not save it.
- MCP is stateless. State belongs to browser sessions, not connections.

## Test

```sh
BROWSER_MCP_CHROMIUM=/path/to/chrome go test -race ./...   # needs Xvfb; browser tests skip without chrome
e2e/run-container.sh IMAGE                                 # Linux with Docker
```

Set `BROWSER_MCP_NO_SANDBOX=true` where user namespaces are unavailable.
