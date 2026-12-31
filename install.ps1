$ErrorActionPreference = "Stop"

$GoRepo = if ($env:KAZUSA_REPO) { $env:KAZUSA_REPO } else { "https://github.com/kaaelix/kazusa-go.git" }
$WebRepo = if ($env:KAZUSA_WEB_REPO) { $env:KAZUSA_WEB_REPO } else { "https://github.com/f1yingbanana/kazusa.git" }
$GoDir = if ($env:KAZUSA_DIR) { $env:KAZUSA_DIR } else { "kazusa-go" }
$WebDir = if ($env:KAZUSA_WEB_DIR) { $env:KAZUSA_WEB_DIR } else { "kazusa" }
$BackendOnly = $env:KAZUSA_BACKEND_ONLY -eq "1"

$Required = if ($BackendOnly) { @("git", "go") } else { @("git", "go", "node", "npm") }
foreach ($cmd in $Required) {
    if (-not (Get-Command $cmd -ErrorAction SilentlyContinue)) {
        Write-Error "Missing required command: $cmd"
        exit 1
    }
}

if ((Test-Path "go.mod") -and (Test-Path "cmd\kazusa")) {
    $GoAbs = (Get-Location).Path
    $BaseDir = Split-Path -Parent $GoAbs
} else {
    $BaseDir = (Get-Location).Path
    if (Test-Path "$GoDir\.git") {
        git -C $GoDir pull --ff-only
    } else {
        git clone $GoRepo $GoDir
    }
    $GoAbs = (Resolve-Path $GoDir).Path
}

$WebAbs = if ([System.IO.Path]::IsPathRooted($WebDir)) { $WebDir } else { Join-Path $BaseDir $WebDir }
$WorldDir = Join-Path $WebAbs "apps\kazusa\world"

function New-OwnerToken {
    $bytes = New-Object byte[] 24
    [System.Security.Cryptography.RandomNumberGenerator]::Fill($bytes)
    return ([BitConverter]::ToString($bytes) -replace "-", "").ToLowerInvariant()
}

Write-Host "Building kazusa-go..."
Push-Location $GoAbs
try {
    New-Item -ItemType Directory -Force -Path "bin" | Out-Null
    $env:CGO_ENABLED = "0"
    go build -o bin\kazusa.exe .\cmd\kazusa
} finally {
    Pop-Location
}

$GoEnv = Join-Path $GoAbs ".env.local"
if (-not (Test-Path $GoEnv)) {
    $Token = New-OwnerToken
    @(
        "KAZUSA_PORT=18789"
        "KAZUSA_DATA_DIR=./data"
        "KAZUSA_NEXT_URL=http://127.0.0.1:3000"
        "KAZUSA_OWNER_TOKEN=$Token"
        "KAZUSA_WIKI_DIR=$(Join-Path $WorldDir 'shared\wiki')"
        "KAZUSA_WORKSPACES_DIR=$(Join-Path $WorldDir 'workspaces')"
    ) | Set-Content -Path $GoEnv -Encoding UTF8
}

if ($BackendOnly) {
    Write-Host ""
    Write-Host "Ready: $GoAbs\bin\kazusa.exe"
    exit 0
}

if (Test-Path "$WebAbs\.git") {
    git -C $WebAbs fetch --tags --force origin main
    $dirty = git -C $WebAbs status --porcelain --untracked-files=no
    if (-not $dirty) {
        git -C $WebAbs merge --ff-only origin/main
    }
} else {
    Write-Host "Cloning upstream frontend (f1yingbanana/kazusa)..."
    git clone --filter=blob:none $WebRepo $WebAbs
}

Write-Host "Installing frontend dependencies & building @kazusa/web..."
Push-Location $WebAbs
try {
    npm ci --no-audit --no-fund
    npm --workspace @kazusa/web run build
} finally {
    Pop-Location
}

$WebEnv = Join-Path $WebAbs "apps\web\.env.local"
if (-not (Test-Path $WebEnv)) {
    $line = Get-Content $GoEnv | Where-Object { $_ -match '^KAZUSA_OWNER_TOKEN=' } | Select-Object -First 1
    $Token = if ($line) { ($line -split '=', 2)[1] } else { New-OwnerToken }
    @(
        "KAZUSA_GATEWAY_URL=http://127.0.0.1:18789"
        "OPENCLAW_GATEWAY_TOKEN=$Token"
        "KAZUSA_AUTH_MODE=local"
        "KAZUSA_WORLD_DIR=$WorldDir"
    ) | Set-Content -Path $WebEnv -Encoding UTF8
}

Write-Host ""
Write-Host "Installed!"
Write-Host "  Backend:  $GoAbs"
Write-Host "  Frontend: $WebAbs"
Write-Host ""
Write-Host "Start Kazusa (with Settings -> Updates enabled):"
Write-Host "  cd `"$GoAbs`"; node scripts\supervise.mjs"
Write-Host ""
Write-Host "Then open http://127.0.0.1:3000"
