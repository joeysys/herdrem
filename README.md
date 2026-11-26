<p align="center">
  <img src="web/public/brand-mark.png" alt="herdrem" width="128">
</p>

# herdrem

Monitor and approve [herdr](https://herdr.dev) agents from your phone or desktop browser — no SSH required.

A single Go binary (`Herdrem`) serves a Vue 3 PWA and a WebSocket relay that bridges your local [herdr](https://github.com/herdrdev/herdr) agents to any browser, on any device.

## Features

- **Web PWA** — approve blocked agents with one tap; works as a mobile PWA and a desktop web app
- **Live terminal** — stream agent output, send input over WebSocket
- **File browser** — navigate, preview, edit, download and upload files remotely (upload: pick or drag files into the open folder, up to 100 MB each; an existing file is only replaced when you choose to). In a text-file preview, open **Git Blame** to see line attribution for the committed HEAD version.
- **Input history** — every shell command and agent prompt sent through the app is remembered on the relay (`history.json` in the data directory), so it follows you across devices. Open it with the History button, or Ctrl/Cmd+R when installed as an app (a browser tab keeps that chord as reload). Search by pane, workspace (default) or the whole relay, and reuse an entry in any pane; suggestions appear as you type. Text that looks like a password or token is never saved, and a line starting with a space is skipped. Starred entries stay when history is cleared. Clear it from the history panel or from Settings.
- **Search** — find text in a pane's output or in a previewed file with the Search button, or Ctrl/Cmd+F when installed as an app (a browser tab keeps that chord as the browser's own find)
- **Git diff & log** — the diff panel tabs are *status*, *unstaged*, *cached* (staged changes, `git diff --cached`), *commit* (`git show`), *range* (two commits) and *log*. A diff is a *patch* or a *name-status* file list. *log* shows `git log` with *oneline*, *graph* and *all* switches (remembered per device), and each hash opens that commit
- **Git status, stage & commit** — the terminal's Git diff button opens that panel on *status* when the relay supports commits, and on *unstaged* otherwise. An agent card's menu has *git diff* and *git status* as well. On *status*, tick files (or all) to `git add`, unstage, open a file's diff, and commit with a message — or set a *commit command* (shared via relay prefs) that the relay runs with `sh` in the repo folder instead (no input, 5-minute limit, output shown). Ahead/behind of the upstream can fetch, fast-forward pull, or push the current branch to that upstream (never a named remote, never forced)
- **Cloudflare tunnels** — one-flag public exposure with token/basic-auth/PIN gates
- **HTML preview** — sandboxed iframe preview of HTML files with CSP hardening
- **Token auth** — when `HERDREM_TOKEN` is unset (dev), only a same-origin page on `localhost` / `127.0.0.1` / `::1` may connect without a token. Once the token is set, **every** connection needs it, including localhost.
- **17 themes** — default, modern, herdr, e-ink, e-ink color, sand, clay, dune, nord, rose, dracula, kanagawa, midnight, dark, light, modern dark, modern light

## Screenshots

<p align="center">
  <img src="assets/screenshots/desktop.jpg" alt="Desktop: agent list beside a live terminal" width="384">
  <img src="assets/screenshots/mobile-strip.jpg" alt="Phone: agent list, terminal, and file preview" width="438">
</p>

## Quick Start

```bash
# Build web + Go binary.
# HERDREM_PWA_NAME is optional and build-time only (default Herdrem).
# It is the home-screen / install label, not a herdrem.env setting.
make build
# HERDREM_PWA_NAME='Acme Ops' make build

# Run the relay locally (loopback only)
./herdrem serve --web

# Or dev mode (hot web rebuild via Vite watch)
make dev
```

For same-LAN access from a phone or another machine, opt in to a non-loopback bind and set a token.
Generate the token, print it once so you can enter it in the browser, and start the relay:

```bash
export HERDREM_TOKEN="$(openssl rand -hex 16)"
echo "Relay token: $HERDREM_TOKEN"
HERDREM_BIND=0.0.0.0 ./herdrem serve --web
```

Open `http://<lan-ip>:8766` in a browser on the phone or another device and enter the displayed token when the PWA
prompts for it. The token is required even though the page is served by the
relay, because the LAN address is not an exempt local host. Note that the relay
does not print the token in its startup logs.

Or expose via Cloudflare tunnel (also requires a token):

```bash
export HERDREM_TOKEN="$(openssl rand -hex 16)"
echo "Relay token: $HERDREM_TOKEN"
./herdrem serve --web --tunnel
```

## Deployment

On a Linux host, the installer script sets everything up in one step — it
builds `herdrem` from a clone when it can, otherwise uses the bundled binary
or downloads the latest release, writes the env file, and installs and
enables a systemd user service with user lingering so the relay survives
logout and reboot:

```bash
./deploy/install.sh            # from a source checkout
./deploy/install.sh --binary   # from a binary bundle (herdrem next to deploy/)
./deploy/install.sh --dry-run  # preview the actions without changing anything
```

Or pipe the installer straight through bash — no checkout needed. Run from
inside a clone it builds with `make build`; otherwise it downloads the latest
release binary from GitHub, then installs the same systemd user service:

```bash
curl -fsSL https://github.com/joeysys/herdrem/releases/latest/download/install.sh | bash
```

**Without systemd**, the relay runs as a foreground process: `scripts/start.sh`
builds web + Go and execs `herdrem serve --web`, and `scripts/dev.sh` does the
same with a Vite watch. Configuration comes from the process environment plus
`~/.config/herdrem/herdrem.env`, which the binary loads automatically — see
[Configuration](#configuration). Keeping it running across logouts without
systemd is up to you (`tmux`, `nohup`, a supervisor of choice, etc.).

Docker is only supported for serving the static Web/PWA; it does not run the
relay. See [deploy/README.md](deploy/README.md) for the remaining options
(`--no-linger`, `HERDR_BIN`), the equivalent manual steps, and tunnel mode.

## Configuration

All config is environment-based (see `internal/config/config.go`). The binary
reads `HERDREM_*`/`HERDR_*` variables from its process environment, and also
loads `~/.config/herdrem/herdrem.env` itself when the file exists
(dotenv-style: `KEY=VALUE`, `#` comments, quotes allowed). File values only
fill in variables that aren't already set, so a real environment always wins —
the same precedence systemd applies between `Environment=` and
`EnvironmentFile=`, which is why the installed unit keeps working unchanged.

```bash
./herdrem serve --web                       # auto-loads ~/.config/herdrem/herdrem.env
./herdrem serve --web --env-file /etc/herdrem.env  # explicit path (must exist)
HERDREM_PORT=9000 ./herdrem serve --web     # env vars still override the file
```

`./herdrem doctor` runs read-only diagnostics (herdr in PATH and per-host
version, token vs bind address, cloudflared) and exits non-zero on failure —
useful before first install or when setting up on a new machine.

| Env | Default | Description |
|-----|---------|-------------|
| `HERDREM_PORT` | `8766` | Listen port |
| `HERDREM_BIND` | `127.0.0.1` | Listen address; non-loopback binds require a token |
| `HERDREM_TOKEN` | _(empty = localhost same-origin only)_ | Shared secret. Empty is allowed only for loopback same-origin with no token configured; if this is set, localhost needs it too |
| `HERDREM_BACKENDS` | `tui` | Comma-separated enabled session backends: `tui`, `core` (`herdr-core`), or `tui,core` |
| `HERDREM_CORE_SOCKET` | _(auto-discover)_ | Local `herdr-core` Unix socket path, or `stdio:<cmd>` (e.g. `stdio:hc connect` / `stdio:ssh box hc connect`) |
| `HERDREM_CORE_INSTANCE` | `local` | Instance ID for the default `herdr-core` source |
| `HERDREM_CORE_INSTANCES` | — | Comma-separated `<id>=<socket-or-stdio:...>` entries (one access path per Core instance) |
| `HERDREM_CORE_ROOTS` | — | Comma-separated approved root directories enforced for Core `terminal.run` and File/Git access |
| `HERDREM_CORE_HOST_MAP` | — | Comma-separated `<machine>=<ssh-host>` mappings authorizing remote Core machine aliases for File/Git services |
| `HERDR_BIN` | `herdr` | Path to herdr binary |
| `HERDR_REMOTES` | — | Comma-separated SSH remotes (optional). Background workspace Git dirty-indicator probing uses Linux `/proc` FD-pinning and requires `python3` + `git` (`>= 2.41`, for `--attr-source`) on SSH remotes (degrading safely to `unknown` when unavailable) |
| `HERDREM_KINDS` | — | Comma-separated agent kind filter (optional) |
| `HERDREM_DATA_DIR` | `~/.config/herdrem` | Data directory |
| `HERDREM_STATIC` | — | Override embedded static dir (debug) |
| `HERDREM_TUNNEL_PORTS` | — | Extra allowed ports/ranges on top of `5173,3000,8080,4173` (e.g. `8000-8100,9000`). Privileged ports (`<1024`) and malformed tokens are ignored |
| `HERDREM_ALLOW_DIRECT_TUNNEL` | off | Set to `1` to allow ungated (`direct`) port tunnels |
| `HERDREM_TUNNEL_MAX` | `8` | Cap on concurrent starting+active port tunnels |
| `HERDREM_WEBPUSH_PROXY` | — | `http`/`https`/`socks5` proxy URL for outbound posts to browser push services. Set it when the relay's direct egress to them (FCM, Mozilla, Apple) is blocked; per-IP endpoint checks then apply to literal addresses only |

### Relay authentication

- **No token** (local dev): only a same-origin page on `localhost` /
  `127.0.0.1` / `::1` may connect.
- **Token set**: every connection needs it — including localhost. Non-loopback
  binds and `--tunnel` refuse to start without one; generate it with
  `openssl rand -hex 16` (short tokens trigger a startup warning).

The token page appears only when the token is missing or the server rejects
it. A timeout or an unreachable relay stays on the reconnect path and does
not ask for a token. Enter a token in the login field or relay settings;
`?token=` URLs are not accepted. The token is stored
per-relay in tab `sessionStorage` (never `localStorage`): it survives reloads
but dies with the tab, and a 401 or deleting/changing the relay drops it.
Same-origin login also mints an HttpOnly session cookie (not the token) with a
7-day idle limit. The PWA renews that cookie on each connect and every 30
minutes while the socket stays up, so a phone that opens the installed app
daily does not re-prompt; a week without a successful connect does.

### Port forwarding (Cloudflare quick tunnels)

From the PWA tunnel panel (or `tunnel_create` over the relay WebSocket), the
relay can publish a local HTTP port as `https://*.trycloudflare.com`.

| Rule | Default |
|------|---------|
| Allowed ports | `5173`, `3000`, `8080`, `4173` |
| Extra ports | `HERDREM_TUNNEL_PORTS` — singles or ranges (`8000-8100,9000`). Malformed tokens are ignored. Privileged ports (`<1024`) are never forwarded |
| `direct` (no PIN/Basic gate) | Off. Set `HERDREM_ALLOW_DIRECT_TUNNEL=1` to show/enable it. Anyone with the URL then has full access to that port |
| Concurrent tunnels | 8 (`HERDREM_TUNNEL_MAX`) |

`token_gate` (default) and `basic_auth` still sit in front of the published
port. `--tunnel` on `herdrem serve` is the **relay itself**, not these
per-port forwards; it still requires `HERDREM_TOKEN`.

## Development

```bash
# Frontend
cd web && npm install && npm run dev    # Vite dev server

# Backend
go build ./cmd/herdrem                  # Build binary
go test ./...                           # Run tests

# Full dev loop (Vite watch + Go binary serving webdist/)
make dev
```

## Architecture

```
cmd/herdrem/main.go      Entry point — flags, config, server bootstrap
internal/
  config/                Env-based config
  coreclient/            herdr-core OpenRPC, framed attach, events & approval client
  herdr/                 herdr CLI/protocol client
  httpserver/            HTTP server, WebSocket hub, tunnel gate, file preview
  hub/                   Pub/sub hub for agent events
  poll/                  herdr poll loop
  protocol/              Wire protocol types
  service/               Tunnel service (cloudflared), agent service
  store/                 In-memory state store
  auth/                  Token + PIN auth (constant-time compare)
web/                     Vue 3 + Pinia + Vite PWA
webdist/                 Embedded build output (go:embed)
scripts/                 dev.sh (hot reload), start.sh (one-shot)
deploy/                  systemd unit, env template, deployment guide
```

## License

See [LICENSE](LICENSE) file for details.

## Acknowledgements

Inspired by [herdr-remote](https://github.com/dcolinmorgan/herdr-remote).
