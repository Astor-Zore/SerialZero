# SerialZero

**A professional serial terminal for Windows — native shell emulation, real-time visualization, zero clutter.**

[![GitHub](https://img.shields.io/github/stars/Astor-Zore/SerialZero?style=social)](https://github.com/Astor-Zore/SerialZero)

**[English](README.md) · [中文](README.zh-CN.md)**

---

## Overview

SerialZero pairs a single-file Go backend with an embedded web frontend, delivered as one native Windows executable with no runtime dependencies. A frameless WebView2 window hosts a terminal built with xterm.js; serial data streams over WebSocket with sub-millisecond latency.

<p align="center">
  <img src="https://github.com/Astor-Zore/SerialZero/raw/master/pictures/title.png" alt="SerialZero" width="640">
</p>

| | |
|---|---|
| **Shell mode** | Full ANSI/VT terminal emulation — escape codes, colors, cursor control, exactly as a real terminal |
| **RAW mode** | Traditional serial view with virtualized rendering — hundreds of thousands of lines at 60 fps |
| **Quick commands** | One-click chips with `Ctrl+1..9` hotkeys; editable inline |
| **Command palette** | `Ctrl+K` — fuzzy search every action in the app |
| **Highlighting** | Per-session `regex:color` rules, applied in real time |
| **Session logs** | Automatic per-connection logging with timestamp gutters |
| **Undo** | Cleared the buffer by mistake? Undo restores it for 5 seconds |
| **Echo suppression** | Device loopback is filtered automatically |
| **Lua automation** | Scripted send/wait sequences in `./scripts/` |
| **Multi-instance** | Run several SerialZero windows on different ports |
| **AI & Agent API** | REST + MCP — let an AI agent read your serial port and send commands |

## AI & Automation

SerialZero exposes the serial port to AI agents over localhost — no cloud, no plugins, just one server inside the app.

<p align="center">
  <img src="https://github.com/Astor-Zore/SerialZero/raw/master/pictures/agent_architecture.svg" alt="Agent architecture" width="700">
</p>

Once connected, an agent sees the same stream you do in the terminal: every received byte lands in a ring buffer (last 4096 entries) with a monotonic `seq`, so agents poll incrementally — `GET /api/data?since=N` returns only new entries, and `truncated` tells them to reset when the buffer wrapped.

<p align="center">
  <img src="https://github.com/Astor-Zore/SerialZero/raw/master/pictures/agent_ui.svg" alt="AI & Agent access — UI walkthrough" width="780">
</p>
<p align="center"><sub>Ctrl+K → "AI & Agent: API access" → copy the ready-made command → talk to your AI</sub></p>

### Give it to Claude Code (one line)

In the app: `Ctrl+K` → **"AI & Agent: API access"** — copy the ready-made install command, paste it into a terminal, done. The agent endpoints live on a **fixed port (8765 by default)**, so the registration survives restarts and multi-instance runs:

```bash
claude mcp add --transport http serialzero http://localhost:8765/mcp \
  --header "Authorization: Bearer <your-api-key>"
```

The key is auto-generated on first run (one per install, stored in `config.toml`) and can be rotated anytime from the same dialog.

### Give it to anything else (REST)

```bash
# status — where's my watermark?
curl -H "Authorization: Bearer <key>" localhost:8765/api/status

# incremental read — poll with `next` from the previous response
curl -H "Authorization: Bearer <key>" "localhost:8765/api/data?since=0"

# send to the device
curl -X POST -H "Authorization: Bearer <key>" -H "Content-Type: application/json" \
     -d '{"data":"uptime"}' localhost:8765/api/send

# list COM ports
curl -H "Authorization: Bearer <key>" localhost:8765/api/scan

# clear the buffer — reads start fresh afterwards
curl -X POST -H "Authorization: Bearer <key>" localhost:8765/api/clear
```

Claude Desktop / other MCP clients: add the same URL + `Authorization` header to your `mcpServers` config.

### What the agent gets

Ten MCP tools (or their REST equivalents):

- `serialzero_status` — connection state, sequence watermark, device idle time
- `serialzero_read` — incremental read with ANSI stripping and substring filtering
- `serialzero_send` — send + wait-for-response in one call (`expect`)
- `serialzero_send_batch` — up to 20 commands per call, each with its own expect
- `serialzero_wait` — block until a pattern appears in device output
- `serialzero_grep` — search the full session log with incremental watermark
- `serialzero_scan` — list available COM ports
- `serialzero_connect` — open/re-open the port (agent self-recovery)
- `serialzero_script` — run/stop Lua automation scripts in the background
- `serialzero_clear` — reset the buffer (and rotate the log) for a fresh test epoch

Each tool's description teaches the agent the protocol — agents need no extra docs.

### Try saying (to your AI)

Once installed, just talk:

- **"What is the device printing right now?"** — the agent reads the stream and summarizes it
- **"Send uptime and tell me what it replies"** — send + read-back in one turn
- **"Watch the serial port and tell me when you see an error"** — the agent watches while you work

The terminal window stays yours; the agent simply reads and writes the same port from the side. Every agent send pops a toast in the UI and is mirrored to the session log with an `>>agent>` marker, so you always see what the agent is doing.

### End-to-end example

```text
You:    what is the device printing?
Agent:  [serialzero_status]  → connected, COM58, rx_seq=234
        [serialzero_read since=234]
        → device heartbeat: battery 100% (4.48V), temp 27.7°C …
        → one <err> level line in the last minute: [BT] link timeout

You:    send uptime
Agent:  [serialzero_send "uptime" expect="uptime"]
        → up 2 days, 3 users, load 0.12 0.10 0.09
```

## Quick Start

1. Run `SerialZero.exe` — a native window opens; no browser tab needed.
2. `F3` to scan ports, `F2` to connect.
3. Type in the terminal. That's it.

Or open `http://localhost:8080` from any browser on the same machine.

## Keybindings

| Action | Key |
|---|---|
| Connect / disconnect | `F2` |
| Scan ports | `F3` |
| Command palette | `Ctrl+K` |
| Quick command 1–9 | `Ctrl+1..9` |
| Toggle mode | click `SHELL`/`RAW` badge (bottom-left) |
| Send history | `↑` / `↓` |
| Close modal / palette | `Esc` |

## Configuration

`config.toml` is generated with defaults on first run; most settings are editable live from the sidebar and saved silently.

```toml
[serial]
port = "COM43"
baud = 115200
databits = 8
stopbits = 1
parity = "N"

[log]
path = "./logs"          # anchored to the exe directory

[ui]
font = "Cascadia Code"   # any monospace font detected on the system
fontsize = 14
timestamp = true
shell = true

[highlight]
groups = ["error:#ff0000", "warn:#ffa500", "ok:#00ff00"]

api_key = "..."          # auto-generated; used by agents
mcp_port = 8765          # fixed port for /mcp and /api
```

## Build

Requires Go 1.20+ and a Windows toolchain:

```bash
go mod tidy
go build -ldflags="-H windowsgui" -o SerialZero.exe
```

The frontend is embedded at compile time — the binary is the whole distribution.

## Architecture Notes

- `main.go` — backend: Win32 frameless window, WebView2 host, Gin server, serial I/O, Lua engine
- `static/` + `index.html` — embedded frontend (xterm.js, virtualized raw view)
- `scripts/` — Lua automation scripts (`send`, `delay`, `log`, `wait`)
- `winres/` — icon resources (`.syso` files are pre-built; regenerate only if the icon changes)

Serial port discovery reads the Windows registry (`HARDWARE\DEVICEMAP\SERIALCOMM`), so builds target Windows only.

## Contributing

By [Astor.Jiang](https://github.com/Astor-Zore) — issues and PRs welcome.

## License

MIT
