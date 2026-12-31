# kazusa-go

Go backend for [Kazusa](https://github.com/f1yingbanana/kazusa) without Node.js or OpenClaw.

## Upstream Sync

- **Upstream version:** `@openrp-ai/kazusa` `0.1.0`
- **Synced to commit:** [`82c22ec`](https://github.com/f1yingbanana/kazusa/commit/82c22ec9e09149982c01493f8d4e1f60f9c92a2c) (2026-12-31, `#275`)
- **Included latest PRs:** `#272` (brain trace closing classification & run status), `#273` (voice moment timeout cleanup), `#275` (stories & lessons replace bedtime `reflect`/`sleep`), `#276` (clearer `left-chat` text), `#279` (`defaultStartDate` & stable journal `id`), `#280` (background pacing & `simulation` settings), `#282` (minor characters move on after activity ends), `#283` (`POST /kazusa/player/activity` & up-close companion activity descriptions), `#285` (drawn stickers for Discord), `#286` (interrupted `speak` reports who turned away or left), `#287` (`explained` AI-review link on world updates & world-update check), `#288` (indexed `since`/`chunksOver`/`visitorNamed` & `PageLink.said`), `#289` (story wiki pages, `OwnLife`, lessons, story activation & recall), `#290` (background `stories` look-back & `story-judgment`/`story-memory` skills)
- **Excluded:** Kazusa Cloud (`world/publish`) and OpenClaw-specific shims

## Linux / macOS

Requires `git` and Go 1.27 (`CGO_ENABLED=0`).

```sh
curl -fsSL https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.sh | sh
```

Edit `.env.local`, then run:

```sh
cd kazusa-go
set -a && . ./.env.local && set +a
./bin/kazusa
```

## Windows (PowerShell)

Requires `git` and Go 1.27 (`CGO_ENABLED=0`).

```powershell
irm https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.ps1 | iex
```

Edit `.env.local`, then run:

```powershell
cd kazusa-go
Get-Content .env.local | Where-Object { $_ -match '^[A-Za-z_]' } | ForEach-Object {
  $k, $v = $_ -split '=', 2
  [Environment]::SetEnvironmentVariable($k, $v, 'Process')
}
.\bin\kazusa.exe
```

## Frontend (Next.js)

Clone [f1yingbanana/kazusa](https://github.com/f1yingbanana/kazusa) for `apps/web`:

```sh
git clone --depth 1 https://github.com/f1yingbanana/kazusa.git
cd kazusa
npm install
```

Create `apps/web/.env.local` (set `OPENCLAW_GATEWAY_TOKEN` to the same value as `KAZUSA_OWNER_TOKEN`):

```env
KAZUSA_GATEWAY_URL=http://127.0.0.1:18789
OPENCLAW_GATEWAY_TOKEN=your-owner-token
KAZUSA_AUTH_MODE=local
KAZUSA_WORLD_DIR=/path/to/world
```

Build and start `apps/web` (for public hosting, set `KAZUSA_AUTH_MODE=public`):

```sh
cd apps/web
npm run build
npm run start
```

Open `http://127.0.0.1:3000`.

### In-App Updates (`Settings -> Updates`)

To run both the Go backend and upstream `apps/web` under one supervisor so **Settings -> Updates** updates the frontend from `f1yingbanana/kazusa` and the Go backend from `kaaelix/kazusa-go` without modifying `apps/web`:

```sh
KAZUSA_WEB_DIR=/path/to/kazusa node scripts/supervise.mjs
```

Requires a clean (non-shallow) git clone of `f1yingbanana/kazusa`.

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
