# pm0

[![CI](https://github.com/thakurdotdev/pm0/actions/workflows/ci.yml/badge.svg)](https://github.com/thakurdotdev/pm0/actions/workflows/ci.yml)
[![Release](https://github.com/thakurdotdev/pm0/actions/workflows/release.yml/badge.svg)](https://github.com/thakurdotdev/pm0/actions/workflows/release.yml)
[![GitHub Release](https://img.shields.io/github/v/release/thakurdotdev/pm0)](https://github.com/thakurdotdev/pm0/releases)
[![Website](https://img.shields.io/badge/website-pm0.thakur.dev-blue)](https://pm0.thakur.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

A fast, lightweight, PM2-compatible process supervisor written in Go. Same workflow and commands as PM2 (`start`, `status`, `logs`, `scale`, `reload`, `ecosystem`), a fraction of the memory footprint, and native support for any runtime (Node.js, Bun, Deno, Python, Go, Rust, and shell scripts).

Documentation & Benchmarks: [pm0.thakur.dev](https://pm0.thakur.dev)

```text
$ pm0 start api.js -i max        # cluster mode, one port, N workers
$ pm0 status
id │ app │ mode    │ status │ port  │ pid  │ uptime │ crashes │ reloads │ cpu  │ mem
 0 │ api │ cluster │ online │ :3000 │ 7731 │ 12s    │       0 │       0 │ 0.0% │ 46.6mb
 1 │ api │ cluster │ online │ :3000 │ 7738 │ 12s    │       0 │       0 │ 0.0% │ 46.6mb
$ pm0 reload api                 # rolling zero-downtime reload
```

---

## Features

- **Low Memory Footprint**: ~16 MB idle daemon RSS (77% less than PM2).
- **Fast CLI**: Sub-40ms status table response at scale.
- **Standalone Daemon**: Single static Go binary; does not require Node.js for the supervisor daemon.
- **Multi-Runtime Support**: Native execution for Node, Bun, Deno, Python, and compiled binaries.
- **Process Reliability**: Built on Linux cgroup v2 kill paths to guarantee zero orphaned child processes.
- **Zero-Downtime Cluster Mode (Node.js & Bun)**: Kernel `SO_REUSEPORT` socket pooling for rolling updates without dropped connections (Node ≥ 23.2 or Bun; `Bun.serve`, `export default { fetch }`, `node:http` and `node:net` servers all share the port; other runtimes stay fork-mode).
- **Built-in Log Rotation**: Memory-bounded ring buffers with automatic size-based rotation.

---

## Installation

### Automated Install via curl (Recommended)

Detects architecture (`amd64`, `arm64`, `arm`, `386`) and installs the binary:

```sh
# User install (installs to ~/.local/bin)
curl -fsSL https://pm0.thakur.dev/install.sh | bash

# System-wide install (installs to /usr/local/bin)
curl -fsSL https://pm0.thakur.dev/install.sh | sudo bash
```

> If installing without `sudo`, ensure `~/.local/bin` is in your `$PATH` (e.g., `export PATH="$HOME/.local/bin:$PATH"` in `~/.bashrc`).

### Direct Binary Download

Download the pre-compiled static binary directly:

```sh
# Linux amd64 (x86_64)
sudo curl -fsSL https://github.com/thakurdotdev/pm0/releases/latest/download/pm0-linux-amd64 -o /usr/local/bin/pm0 && sudo chmod +x /usr/local/bin/pm0

# Linux arm64 (aarch64)
sudo curl -fsSL https://github.com/thakurdotdev/pm0/releases/latest/download/pm0-linux-arm64 -o /usr/local/bin/pm0 && sudo chmod +x /usr/local/bin/pm0
```

---

## Quick Start

### Starting Applications

```sh
# Node.js
pm0 start server.js --name web               # Single instance (fork mode)
pm0 start server.js -i max                   # Cluster mode (1 worker per CPU, shared port)

# Bun (TypeScript always needs an explicit runtime)
pm0 start server.ts --interpreter bun --name bun-api
pm0 start server.ts --interpreter bun -i max  # Bun cluster mode (shared port)

# package.json scripts: the program is the package manager, the script goes after --
pm0 start npm --name web -- start
pm0 start npm --name web -- run serve
pm0 start bun --name web -- run start        # ~8 MB overhead vs ~65 MB for npm

# Deno
pm0 start server.ts --interpreter deno --name deno-api

# Python
pm0 start app.py --name python-app           # Auto-detects python3

# Compiled Binaries (Go, Rust, C++)
pm0 start ./my-binary --interpreter none --name go-service

# Shell Scripts
pm0 start deploy.sh --name worker            # Auto-detects sh/bash
```

### File or `npm start`?

Start the **file** when you can (`pm0 start dist/index.js`,
`pm0 start src/index.ts --interpreter bun`): no extra process, and cluster
mode works. Go through a **package.json script** only when the script does
real work (chained commands, framework CLIs like `next start`).

| | Direct file | `bun run <script>` | `npm` / `pnpm` / `yarn` script |
|---|---|---|---|
| Extra RAM per app | none | ~8 MB | ~65 MB (npm) / ~135 MB (pnpm) |
| Graceful stop/restart, logs, port detection | ✅ | ✅ | ✅ |
| Cluster mode (`-i N`) | ✅ Node ≥ 23.2 / Bun | ✅ | ❌ |

Rules that trip people up:

- `<script>` is one file or binary: `pm0 start "npm run start"` doesn't work; write `pm0 start npm -- run start`.
- pm0 flags go **before** `--`, app arguments **after** it: `pm0 start npm --name web --env PORT=3000 -- start`.
- Always pass `--name` for package managers (otherwise the app is called `npm`).
- Package managers read `package.json` from the working directory: run `pm0 start` in the project folder, pass `--cwd`, or set `cwd: __dirname` in an ecosystem file.

Full guide: [Starting Your App](https://pm0.thakur.dev/docs/starting-apps).

### Process Management

```sh
pm0 --version                        # Same as pm0 version
pm0 status                           # View process status table
pm0 logs web --lines 100             # Stream logs with backlog
pm0 logs web --lines 100 --nostream  # Print backlog and exit
pm0 describe web                     # Detailed app metadata, uptime, and memory
pm0 scale web +2                     # Scale cluster workers up (+2) or down (-1)
pm0 reload web                       # Reuse the current settings
pm0 reload ecosystem.config.js --only web --env production
pm0 restart web                      # Hard restart
pm0 stop web                         # Stop process
pm0 delete web                       # Remove process from supervision
```

Inspection commands connect to the daemon under `PM0_HOME` (default `~/.pm0`). If none answers, check the user and home directory. Only commands that change state can start a daemon.

The **crashes** column shows the current unstable restart count used by `max_restarts`. If the app exhausts its budget, the table shows the limit until a manual restart or reload. **Reloads** counts rolling replacements. Both the reload count and total restart count are saved by `pm0 save` and `pm0 update` and restored on resurrection. The PM2-compatible `jlist` field `restart_time` still includes manual and automatic restarts and reloads.

File-based reload reads the full settings again for each selected app. Use `start` for new apps and `scale` for instance count changes. Workers keep their IDs. pm0 validates the selected apps together and retains the originals until all replacements pass. If one fails, pm0 rolls back the batch. Allow temporary capacity for both sets of workers. When the port can be shared, the old worker serves until the replacement passes its readiness checks. An exclusive port requires a brief stop first. Update the running daemon after installing a new binary to enable config reload and reload counts.

### Upgrading pm0

Interactive process tables can show a one-line update notice. The first request schedules a background release check in the daemon. Later tables use the cached result for 24 hours. Pipes, CI, logs and JSON output skip checks and notices. Set `PM0_NO_UPDATE_NOTIFIER=1` to opt out. Use `NO_COLOR=1` for plain text.

```sh
pm0 upgrade --check                  # is a newer release out?
pm0 upgrade                          # download, verify SHA-256, swap the binary, reload the daemon (apps keep running)
sudo pm0 upgrade                     # for system installs in /usr/local/bin
```

`pm0 update` is different: it only re-execs the daemon with the binary already on disk (like `pm2 update`).

### Persistence and Systemd

```sh
pm0 save                             # Save running process snapshot
pm0 resurrect                        # Restore saved processes
pm0 startup                          # Install systemd service for auto-boot
```

---

## HTTP API (opt-in)

pm0 can expose a local JSON/REST control plane for dashboards and co-located
backend services — list processes with full PM2-compatible data (optionally
with host CPU/load/memory stats), act on them (start, stop, restart, reload,
delete, scale), stream logs over SSE, and clear an app's logs.

Off by default. Enable it with `PM0_HTTP_ADDR` (`host:port` or `unix:/path`),
with `pm0 daemon --http-addr`, or by answering "yes" to the installer prompt
(which writes `$PM0_HOME/config`):

```sh
PM0_HTTP_ADDR=127.0.0.1:9615 pm0 daemon

curl -s http://127.0.0.1:9615/api/v1/processes
curl -s 'http://127.0.0.1:9615/api/v1/processes?system=true'
curl -s -X POST http://127.0.0.1:9615/api/v1/processes/web/restart
curl -s -X POST http://127.0.0.1:9615/api/v1/processes/web/logs/clear
```

It is meant to be bound to loopback (or a Unix socket) only — your own backend
terminates auth and re-exposes it. Browser-originated requests are refused
unless they are loopback-to-loopback, and setting `PM0_HTTP_TOKEN` requires
`Authorization: Bearer <token>` on every call (recommended on shared hosts).
Full contract: [`docs/http-api.md`](docs/http-api.md).

---

## Common Flags

| Flag | Shorthand | Description | Example |
|---|---|---|---|
| `--name` | `-n` | Assign an application name | `--name api` |
| `--interpreter` | | Specify runtime binary (`bun`, `deno`, `none`) | `--interpreter bun` |
| `--instances` | `-i` | Number of instances (`N` or `max`; Node.js and Bun apps share one port via cluster mode, other runtimes run as fork families with no shared port) | `-i max` |
| `--watch` | | Auto-restart on file changes in current directory | `--watch` |
| `--max-memory-restart` | | Auto-restart if memory exceeds limit | `--max-memory-restart 500M` |
| `--env` | | Inject environment variable | `--env PORT=3000` |
| `--parallel` | `-p` | `stop`/`restart`/`delete`: concurrent per-app RPCs. Default `1` = sequential (staggered downtime, ordered ids). `reload` stays sequential by design (zero-downtime + rollback). | `pm0 restart all --parallel 4` |
| `--` | | Pass arguments directly to your script | `-- --port 8080` |

Parallel restarts trade staggered downtime for speed: `pm0 restart all`
restarts one app at a time (each port is empty for ~100ms in turn), while
`pm0 restart all --parallel 4` restarts up to 4 at once (faster wall-clock,
but all selected ports go down together and N runtimes booting at once
spikes CPU/RSS on small boxes). Per-app semantics are unchanged either way
(`SIGINT` -> `kill_timeout` -> `SIGKILL` through the actor mailbox).

---

## Ecosystem File

`pm0` supports PM2-compatible `ecosystem.config.js` configurations:

```js
module.exports = {
  apps: [
    {
      name: "api",
      script: "./server.ts",
      interpreter: "bun",
      instances: 2,
      exec_mode: "cluster",     // required in ecosystem files; both share PORT
      env: {
        PORT: 3000
      }
    },
    {
      name: "web",
      script: "npm",            // a package.json script...
      args: "start",            // ...named in args
      cwd: __dirname            // so npm finds this folder's package.json
    }
  ]
};
```

Start the ecosystem config:
```sh
pm0 start ecosystem.config.js
```

---

## Benchmarks: pm0 vs PM2

Tested under identical workloads (2 vCPU / 3.9 GB Linux environment):

| Metric | PM2 7.0.4 | pm0 1.0.1 | Difference |
|---|---|---|---|
| `list` @ 500 apps | 245 ms | **38.5 ms** | **6.4x faster** |
| Ecosystem start @ 500 apps | 1.97 s / 139 MB | **0.31 s / 78 MB** | **6.3x faster, -44% RSS** |
| Daemon RSS (idle) | 69 MB | **16 MB** | **-77% memory** |
| Idle CPU @ 0 apps | 0.033% | **0.033%** | **Parity** |
| Cluster `-i 2` throughput | 25.8k req/s | **27.3k req/s** | **Higher throughput** |
| 1,200 restart ops | 238 ms / 290 s | **6.5 ms / 9.3 s** | **37x faster** |
| Sustained 100 MB/s log flood | 20.2% CPU | **5.7% CPU** | **3.6x less CPU** |
| Log rotation | Module required | **Built-in** | **Size-based copytruncate** |

---

## Requirements

- **Operating System**: Linux (uses cgroup v2 or pgid process tracking)
- **Cluster Mode**: Node ≥ 23.2 or Bun (kernel ≥ 3.9 `SO_REUSEPORT`)
- **Fork Mode**: Supports any runtime or executable (Bun, Node, Python, Go, Rust, shell)

---

## Building from Source

Requires Go ≥ 1.26:

```sh
git clone https://github.com/thakurdotdev/pm0.git
cd pm0
make build
sudo make install    # Installs to /usr/local/bin (PREFIX overridable)
```

---

## License

[MIT](LICENSE)
