# browser-mcp

An MCP server that gives AI agents a real Chromium browser, and gives you a web
UI to watch them live, take over, or stop them.

- **Isolated sessions.** Each has its own cookies, storage and downloads, and
  outlives the MCP connection. Clients only see their own.
- **Made for agents.** Pages are read as compact text outlines with element
  refs, including cross-origin iframes and shadow DOM. Long pages come in parts
  and can be filtered.
- **Contained.** All browser traffic passes a built-in proxy that blocks private
  networks and cloud metadata.

## Run

```sh
curl -O https://raw.githubusercontent.com/denysvitali/browser-mcp/main/deploy/seccomp.json
docker run --rm --security-opt seccomp=seccomp.json \
  -p 127.0.0.1:8080:8080 -p 127.0.0.1:8081:8081 \
  ghcr.io/denysvitali/browser-mcp
```

MCP is at `http://localhost:8080/mcp` (streamable HTTP), the web UI at
`http://localhost:8081`.

> **There is no authentication.** Put a proxy that authenticates in front of
> both ports. The UI shows and controls *everyone's* sessions, so protect it
> separately, and keep `Host` intact or its websockets are refused.

Chromium's sandbox needs unprivileged user namespaces, which Docker's default
seccomp profile blocks; `deploy/seccomp.json` is that profile plus what the
sandbox needs. On Ubuntu 23.10+ hosts, AppArmor blocks them as well: set
`kernel.apparmor_restrict_unprivileged_userns=0`. On Talos, raise
`user.max_user_namespaces`. Where that is impossible, `BROWSER_MCP_NO_SANDBOX=true`
works, but then a browser exploit can reach every session's cookies.

## Tools

| | |
|---|---|
| Sessions | `session_create` `session_list` `session_close` |
| Navigation | `navigate` `history` `tabs` |
| Reading | `snapshot` `screenshot` `wait_for` `downloads` |
| Acting | `click` `hover` `drag` `type` `upload_file` `press_key` `select_option` `scroll` `handle_dialog` |
| Opt-in | `evaluate` `profile_delete` |

Agents can work through captchas with the ordinary tools. The browser does not
announce that it is automated, but some sites will detect and refuse it anyway.

## Configuration

Environment variables, all prefixed with `BROWSER_MCP_`:

| Variable | Default | |
|---|---|---|
| `LISTEN` | `:8080` | MCP, downloads and `/healthz` |
| `UI_LISTEN` | `:8081` | Web UI; empty disables it |
| `TRUSTED_PROXIES` | | CIDRs whose `X-Forwarded-*` headers are believed |
| `CLIENT_ID_HEADER` | | Identify clients by this header from a trusted proxy (which must overwrite it) instead of by IP |
| `PUBLIC_URL` | from request | Base of download links |
| `ALLOW_NETWORKS` | | Private CIDRs the browser may reach |
| `IDLE_TIMEOUT` | `30m` | Close unused sessions; `0` never |
| `MAX_SESSIONS` | `20` | `0` for no limit |
| `MAX_SESSIONS_PER_CLIENT` | `5` | `0` for no limit |
| `MAX_DOWNLOAD_MB` | `1024` | Per file |
| `VIEWPORT` | `1280x800` | |
| `ENABLE_EVALUATE` | `false` | Offer the `evaluate` tool |
| `ENABLE_WEBGL` | `false` | Software WebGL, for maps and 3D pages; slow, and exposes more of Chromium to pages |
| `NO_SANDBOX` | `false` | See above |
| `CHROMIUM` | `/usr/bin/chromium` | |
| `XVFB` | `Xvfb` | Virtual display; Chromium runs headed on it, since sites block headless browsers |
| `DATA_DIR` | temp dir (`/data` in the image) | Browser files and downloads; wiped on start |
| `PROFILES_DIR` | | Offer saved profiles and keep them here, for instance `/data/profiles` on a volume; needs `CLIENT_ID_HEADER` |
| `LOG_LEVEL` | `info` | |

Clients are told apart by IP address, so those behind one NAT or an untrusted
proxy share their sessions. Set `TRUSTED_PROXIES`, or better `CLIENT_ID_HEADER`,
when that matters.

Sessions live in memory: they end when the server restarts or Chromium crashes.

With `PROFILES_DIR`, agents can pass a `profile` name to `session_create` to
start with the cookies that the last session under that name had when it closed.
Other storage is not kept, and a crash loses what changed since. Each client has
its own profiles, but they are **unencrypted logins on disk**: protect the
volume, and do not share it between servers.
