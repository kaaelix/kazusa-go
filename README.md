# kazusa-go

Go backend for [Kazusa](https://github.com/f1yingbanana/kazusa) without Node.js or OpenClaw.

## Upstream Sync

- **Upstream version:** `@openrp-ai/kazusa` `0.1.0`
- **Synced to commit:** [`8c9d2cf`](https://github.com/f1yingbanana/kazusa/commit/8c9d2cf775463fd3d8c4179ea28784ffd62ef762) (2026-12-30, `#287`)
- **Included latest PRs:** `#272` (brain trace closing classification & run status), `#273` (voice moment timeout cleanup), `#276` (clearer `left-chat` text), `#279` (`defaultStartDate` & stable journal `id`), `#280` (background pacing & `simulation` settings), `#282` (minor characters move on after activity ends), `#283` (`POST /kazusa/player/activity` & up-close companion activity descriptions), `#285` (drawn stickers for Discord), `#286` (interrupted `speak` reports who turned away or left), `#287` (`explained` AI-review link on world updates & world-update check)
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

## Minimum Specs

- Backend only: 1 vCPU, 256 MB RAM (<50 chars) or 512 MB RAM (200+ chars), ~120 MB disk + world files
- Backend + `apps/web` (with 1 GB swap): 1-2 vCPU, 512 MB RAM (pre-build `apps/web` elsewhere, run with `NODE_OPTIONS="--max-old-space-size=128"`)
- Backend + `apps/web` (no swap): 1-2 vCPU, 1 GB RAM

Measured on 2 vCPU Linux with Kivotos (239 active characters, ~500 MB world files): `kazusa-go` ~190 MB RAM, `next-server` ~200 MB RAM.

## Ports

- `18789/tcp` gateway API (`KAZUSA_PORT`)
- `3000/tcp` `apps/web`
