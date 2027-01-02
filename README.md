# kazusa-go

Go backend for [Kazusa](https://github.com/f1yingbanana/kazusa) without Node.js or OpenClaw.

## Upstream Sync

- **Upstream version:** `@openrp-ai/kazusa` `0.1.0`
- **Synced to commit:** [`6dfdbc2`](https://github.com/f1yingbanana/kazusa/commit/6dfdbc2b057aedb3cd97a135a773835aff70c3f1) (2026-12-31, `#295`)
- **Included latest PRs:** `#272` (brain trace closing classification & run status), `#273` (voice moment timeout cleanup), `#275` (stories & lessons replace bedtime `reflect`/`sleep`), `#276` (clearer `left-chat` text), `#279` (`defaultStartDate` & stable journal `id`), `#280` (background pacing & `simulation` settings), `#282` (minor characters move on after activity ends), `#283` (`POST /kazusa/player/activity` & up-close companion activity descriptions), `#285` (drawn stickers for Discord), `#286` (interrupted `speak` reports who turned away or left), `#287` (`explained` AI-review link on world updates & world-update check), `#288` (indexed `since`/`chunksOver`/`visitorNamed` & `PageLink.said`), `#289` (story wiki pages, `OwnLife`, lessons, story activation & recall), `#290` (background `stories` look-back & `story-judgment`/`story-memory` skills), `#291` (start worlds paused & `models/ready` startup gate), `#292` (`recall` shows nearest sought story), `#293` (filter timeline to `message.spoken`/`message.texted`), `#294` (starting friends frontmatter & `POST /kazusa/friends/start`), `#295` (`voice-tools` reminder after `voice-anchor`)
- **Excluded:** Kazusa Cloud (`world/publish`) and OpenClaw-specific shims

## Quick Start

Requires `git`, Go 1.27 (`CGO_ENABLED=0`), and Node.js 22+.

**Linux / macOS:**

```sh
curl -fsSL https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.sh | sh && cd kazusa-go && node scripts/supervise.mjs
```

**Windows (PowerShell):**

```powershell
irm https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.ps1 | iex; cd kazusa-go; node scripts\supervise.mjs
```

Open `http://127.0.0.1:3000`.

### What It Does

1. Clones & builds `kazusa-go` (`bin/kazusa`), plus clones [f1yingbanana/kazusa](https://github.com/f1yingbanana/kazusa) (`--filter=blob:none`, fast partial clone) and builds `apps/web`.
2. Auto-generates `.env.local` for both with a matching owner token (existing `.env.local` files are kept untouched).
3. Starts both under `scripts/supervise.mjs` (`KAZUSA_SUPERVISED=1`) so **Settings -> Updates** updates `apps/web` from `f1yingbanana/kazusa` and `kazusa-go` from `kaaelix/kazusa-go` automatically, without modifying the upstream frontend repo.

### Options

- **Backend only:** `curl -fsSL https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.sh | KAZUSA_BACKEND_ONLY=1 sh`
- **Public hosting:** set `KAZUSA_AUTH_MODE=public` in `kazusa/apps/web/.env.local` (and `KAZUSA_WEB_HOST=0.0.0.0` if exposing directly).
- **Supervisor env vars:** `KAZUSA_WEB_DIR` (default `../kazusa` or `../kazusa-ref`), `KAZUSA_WEB_HOST` (`127.0.0.1`), `KAZUSA_WEB_PORT` (`3000`), `KAZUSA_GO_REMOTE` (`origin`), `KAZUSA_GO_BRANCH` (`main`). Run `node scripts/supervise.mjs --check` to verify paths.

## Minimum Specs

- Backend only: 1 vCPU, 256 MB RAM (<50 chars) or 512 MB RAM (200+ chars), ~120 MB disk + world files
- Backend + `apps/web` (with 1 GB swap): 1-2 vCPU, 512 MB RAM (pre-build `apps/web` elsewhere, run with `NODE_OPTIONS="--max-old-space-size=128"`)
- Backend + `apps/web` (no swap): 1-2 vCPU, 1 GB RAM

### RAM Comparison: `kazusa-go` vs Node.js + OpenClaw

Warm steady-state backend RSS on Kivotos (239 characters, ~18k workspace markdown files, ~300 MB SQLite DBs, `maxLLM=16`; lower is better):

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/ram-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="docs/ram-light.png">
  <img alt="Backend RAM Usage: kazusa-go vs Node.js + OpenClaw" src="docs/ram-light.png">
</picture>

| Backend | Startup | Warm (239 chars) | Peak | Notes |
| :--- | ---: | ---: | ---: | :--- |
| **`kazusa-go`** (measured) | ~150 MB | ~300 MB | ~320 MB | Single static binary (`CGO_ENABLED=0`), disk-backed FTS5 (`memory_fts.sqlite`), default `GOGC=100` |
| **`kazusa-go` + `GOMEMLIMIT=180MiB`** | ~140 MB | ~190 MB | ~220 MB | Tighter GC ceiling for small VPS |
| **Node.js + OpenClaw** (typical) | ~350 MB | ~800 MB | ~1,200+ MB | V8 heap overhead + OpenClaw runtime + `sharp`/`libvips` |
| **`next-server` (`apps/web`, measured)** | ~180 MB | ~185–210 MB | ~250 MB | Frontend process (shared by both backends) |

## Ports

- `18789/tcp` gateway API (`KAZUSA_PORT`)
- `3000/tcp` `apps/web`
