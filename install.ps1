$ErrorActionPreference = "Stop"

$Repo = if ($env:KAZUSA_REPO) { $env:KAZUSA_REPO } else { "https://github.com/kaaelix/kazusa-go.git" }
$Dir = if ($env:KAZUSA_DIR) { $env:KAZUSA_DIR } else { "kazusa-go" }

foreach ($cmd in @("git", "go")) {
    if (-not (Get-Command $cmd -ErrorAction SilentlyContinue)) {
        Write-Error "Missing required command: $cmd"
        exit 1
    }
}

if ((Test-Path "go.mod") -and (Test-Path "cmd\kazusa")) {
    $Target = "."
} else {
    if (Test-Path "$Dir\.git") {
        git -C $Dir pull --ff-only
    } else {
        git clone --depth 1 $Repo $Dir
    }
    $Target = $Dir
}

Push-Location $Target
try {
    New-Item -ItemType Directory -Force -Path "bin" | Out-Null
    $env:CGO_ENABLED = "0"
    go build -o bin\kazusa.exe .\cmd\kazusa

    if ((-not (Test-Path ".env.local")) -and (Test-Path ".env.example")) {
        Copy-Item ".env.example" ".env.local"
    }

    $Here = (Get-Location).Path
    Write-Host ""
    Write-Host "Built: $Here\bin\kazusa.exe"
    Write-Host "Edit .env.local, then run in PowerShell:"
    Write-Host "  cd `"$Here`""
    Write-Host "  Get-Content .env.local | Where-Object { `$_ -match '^[A-Za-z_]' } | ForEach-Object { `$k, `$v = `$_ -split '=', 2; [Environment]::SetEnvironmentVariable(`$k, `$v, 'Process') }"
    Write-Host "  .\bin\kazusa.exe"
} finally {
    Pop-Location
}
