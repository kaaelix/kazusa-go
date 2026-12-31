#!/bin/sh
set -eu

GO_REPO="${KAZUSA_REPO:-https://github.com/kaaelix/kazusa-go.git}"
WEB_REPO="${KAZUSA_WEB_REPO:-https://github.com/f1yingbanana/kazusa.git}"
GO_DIR="${KAZUSA_DIR:-kazusa-go}"
WEB_DIR="${KAZUSA_WEB_DIR:-kazusa}"
BACKEND_ONLY="${KAZUSA_BACKEND_ONLY:-0}"

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Missing required command: $1" >&2
    exit 1
  fi
}

need_cmd git
need_cmd go
if [ "$BACKEND_ONLY" != "1" ]; then
  need_cmd node
  need_cmd npm
fi

if [ -f "go.mod" ] && [ -d "cmd/kazusa" ]; then
  GO_ABS="$(pwd)"
  BASE_DIR="$(dirname "$GO_ABS")"
else
  BASE_DIR="$(pwd)"
  if [ -d "$GO_DIR/.git" ]; then
    git -C "$GO_DIR" pull --ff-only
  else
    git clone "$GO_REPO" "$GO_DIR"
  fi
  GO_ABS="$(cd "$GO_DIR" && pwd)"
fi

case "$WEB_DIR" in
  /*) WEB_ABS="$WEB_DIR" ;;
  *) WEB_ABS="$BASE_DIR/$WEB_DIR" ;;
esac

echo "Building kazusa-go..."
(
  cd "$GO_ABS"
  mkdir -p bin
  CGO_ENABLED=0 go build -o bin/kazusa ./cmd/kazusa
)

gen_token() {
  if command -v node >/dev/null 2>&1; then
    node -e "console.log(require('crypto').randomBytes(24).toString('hex'))"
  elif command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 24
  else
    od -An -tx1 -N24 /dev/urandom | tr -d ' \n'
  fi
}

WORLD_DIR="$WEB_ABS/apps/kazusa/world"
if [ ! -f "$GO_ABS/.env.local" ]; then
  TOKEN="$(gen_token)"
  cat > "$GO_ABS/.env.local" <<EOF
KAZUSA_PORT=18789
KAZUSA_DATA_DIR=./data
KAZUSA_NEXT_URL=http://127.0.0.1:3000
KAZUSA_OWNER_TOKEN=$TOKEN
KAZUSA_WIKI_DIR=$WORLD_DIR/shared/wiki
KAZUSA_WORKSPACES_DIR=$WORLD_DIR/workspaces
EOF
  chmod 600 "$GO_ABS/.env.local"
fi

if [ "$BACKEND_ONLY" = "1" ]; then
  echo ""
  echo "Ready: $GO_ABS/bin/kazusa"
  echo "Run:"
  echo "  cd $GO_ABS && set -a && . ./.env.local && set +a && ./bin/kazusa"
  exit 0
fi

if [ -d "$WEB_ABS/.git" ]; then
  git -C "$WEB_ABS" fetch --tags --force origin main
  if [ -z "$(git -C "$WEB_ABS" status --porcelain --untracked-files=no)" ]; then
    git -C "$WEB_ABS" merge --ff-only origin/main || true
  fi
else
  echo "Cloning upstream frontend (f1yingbanana/kazusa)..."
  git clone --filter=blob:none "$WEB_REPO" "$WEB_ABS"
fi

echo "Installing frontend dependencies..."
(
  cd "$WEB_ABS"
  npm ci --no-audit --no-fund
  echo "Building @kazusa/web..."
  npm --workspace @kazusa/web run build
)

WEB_ENV="$WEB_ABS/apps/web/.env.local"
if [ ! -f "$WEB_ENV" ]; then
  TOKEN="$(grep -E '^KAZUSA_OWNER_TOKEN=' "$GO_ABS/.env.local" | head -n 1 | cut -d= -f2- || true)"
  [ -n "$TOKEN" ] || TOKEN="$(gen_token)"
  cat > "$WEB_ENV" <<EOF
KAZUSA_GATEWAY_URL=http://127.0.0.1:18789
OPENCLAW_GATEWAY_TOKEN=$TOKEN
KAZUSA_AUTH_MODE=local
KAZUSA_WORLD_DIR=$WORLD_DIR
EOF
  chmod 600 "$WEB_ENV"
fi

echo ""
echo "Installed!"
echo "  Backend:  $GO_ABS"
echo "  Frontend: $WEB_ABS"
echo ""
echo "Start Kazusa (with Settings -> Updates enabled):"
echo "  cd $GO_ABS && node scripts/supervise.mjs"
echo ""
echo "Then open http://127.0.0.1:3000"
