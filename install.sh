#!/bin/sh
set -eu

REPO="${KAZUSA_REPO:-https://github.com/kaaelix/kazusa-go.git}"
DIR="${KAZUSA_DIR:-kazusa-go}"

for cmd in git go; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "Missing required command: $cmd" >&2
    exit 1
  fi
done

if [ -f "go.mod" ] && [ -d "cmd/kazusa" ]; then
  TARGET="."
else
  if [ -d "$DIR/.git" ]; then
    git -C "$DIR" pull --ff-only
  else
    git clone --depth 1 "$REPO" "$DIR"
  fi
  TARGET="$DIR"
fi

cd "$TARGET"
mkdir -p bin
CGO_ENABLED=0 go build -o bin/kazusa ./cmd/kazusa

if [ ! -f ".env.local" ] && [ -f ".env.example" ]; then
  cp .env.example .env.local
fi

echo ""
echo "Built: $(pwd)/bin/kazusa"
echo "Edit .env.local, then run:"
echo "  cd $(pwd) && set -a && . ./.env.local && set +a && ./bin/kazusa"
