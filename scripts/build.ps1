$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    Write-Host "==> Running Go tests..." -ForegroundColor Cyan
    $env:CGO_ENABLED = "0"
    go test -v ./...
    if ($LASTEXITCODE -ne 0) {
        throw "go test failed with exit code $LASTEXITCODE"
    }

    New-Item -ItemType Directory -Force -Path (Join-Path $repoRoot "dist") | Out-Null
    $outExe = Join-Path $repoRoot "dist\kuaichuan.exe"

    Write-Host "==> Building Windows desktop binary ($outExe)..." -ForegroundColor Cyan
    go build -tags "desktop,production" -ldflags "-w -s -H windowsgui" -o $outExe .
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }

    $info = Get-Item $outExe
    $mb = [math]::Round($info.Length / 1MB, 2)
    Write-Host "==> Build succeeded: $($info.FullName) ($mb MB)" -ForegroundColor Green
}
finally {
    Pop-Location
}
