# kazusa-go

Go backend for [Kazusa](https://github.com/f1yingbanana/kazusa) without Node.js or OpenClaw.

## Upstream Sync

- **Upstream version:** `@openrp-ai/kazusa` `0.1.0`
- **Synced to commit:** [`82c22ec`](https://github.com/f1yingbanana/kazusa/commit/82c22ec9e09149982c01493f8d4e1f60f9c92a2c) (2026-12-31, `#275`)
- **Included latest PRs:** `#272` (brain trace closing classification & run status), `#273` (voice moment timeout cleanup), `#275` (stories & lessons replace bedtime `reflect`/`sleep`), `#276` (clearer `left-chat` text), `#279` (`defaultStartDate` & stable journal `id`), `#280` (background pacing & `simulation` settings), `#282` (minor characters move on after activity ends), `#283` (`POST /kazusa/player/activity` & up-close companion activity descriptions), `#285` (drawn stickers for Discord), `#286` (interrupted `speak` reports who turned away or left), `#287` (`explained` AI-review link on world updates & world-update check), `#288` (indexed `since`/`chunksOver`/`visitorNamed` & `PageLink.said`), `#289` (story wiki pages, `OwnLife`, lessons, story activation & recall), `#290` (background `stories` look-back & `story-judgment`/`story-memory` skills)
- **Excluded:** Kazusa Cloud (`world/publish`) and OpenClaw-specific shims

## Quick Start

Requires `git`, Go 1.27 (`CGO_ENABLED=0`), and Node.js 22+ (for the upstream Next.js frontend).

### 1. Install `kazusa-go` (backend)

Linux / macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/kaaelix/kazusa-go/main/install.ps1 | iex
```

Edit `kazusa-go/.env.local` (set `KAZUSA_OWNER_TOKEN`, your provider/API key, and world paths).

### 2. Clone the upstream frontend (`apps/web`)

Clone [f1yingbanana/kazusa](https://github.com/f1yingbanana/kazusa) next to `kazusa-go` (full clone, not `--depth 1`, so in-app updates can read tags and fast-forward):

```sh
git clone https://github.com/f1yingbanana/kazusa.git
cd kazusa
npm ci
```

Create `kazusa/apps/web/.env.local` (set `OPENCLAW_GATEWAY_TOKEN` to the same value as `KAZUSA_OWNER_TOKEN`; for public hosting, set `KAZUSA_AUTH_MODE=public`):

```env
KAZUSA_GATEWAY_URL=http://127.0.0.1:18789
OPENCLAW_GATEWAY_TOKEN=your-owner-token
KAZUSA_AUTH_MODE=local
KAZUSA_WORLD_DIR=/path/to/world
```

### 3. Run both with one command (recommended)

From `kazusa-go`:

```sh
cd kazusa-go
node scripts/supervise.mjs
```

Open `http://127.0.0.1:3000`.

The supervisor builds `apps/web` if needed, starts both `kazusa-go` (`:18789`) and `apps/web` (`:3000`) with `KAZUSA_SUPERVISED=1`, and watches for updates staged from **Settings -> Updates**. When the owner clicks **Update** in the UI:

1. Frontend updates from `f1yingbanana/kazusa` (runs upstream `applyPending`, `npm ci` if needed, and `next build`) without modifying any file in the upstream repo.
2. Backend updates from `kaaelix/kazusa-go` (`git fetch` + `git merge --ff-only`, then rebuilds `bin/kazusa` if HEAD changed).
3. Both restart automatically and the Settings page reloads.

Optional environment variables for `scripts/supervise.mjs`:

| Variable | Default | Purpose |
| :--- | :--- | :--- |
| `KAZUSA_WEB_DIR` | `../kazusa` (or `../kazusa-ref`) | Path to the cloned `f1yingbanana/kazusa` repo |
| `KAZUSA_WEB_HOST` | `127.0.0.1` | Host for Next.js (`0.0.0.0` for direct external access) |
| `KAZUSA_WEB_PORT` | `3000` | Port for Next.js |
| `KAZUSA_GO_REMOTE` | `origin` | Git remote for backend updates |
| `KAZUSA_GO_BRANCH` | `main` | Git branch for backend updates |

Verify paths without starting anything:

```sh
node scripts/supervise.mjs --check
```

### Running Backend Only

Linux / macOS:

```sh
cd kazusa-go
set -a && . ./.env.local && set +a
./bin/kazusa
```

Windows (PowerShell):

```powershell
cd kazusa-go
Get-Content .env.local | Where-Object { $_ -match '^[A-Za-z_]' } | ForEach-Object {
  $k, $v = $_ -split '=', 2
  [Environment]::SetEnvironmentVariable($k, $v, 'Process')
}
.\bin\kazusa.exe
```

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
