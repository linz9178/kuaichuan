$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    $env:CGO_ENABLED = "0"

    $winresJson = Join-Path $repoRoot "winres\winres.json"
    $sysoFile = Join-Path $repoRoot "rsrc_windows_amd64.syso"
    if ((Test-Path $winresJson) -and ((-not (Test-Path $sysoFile)) -or ((Get-Item $winresJson).LastWriteTime -gt (Get-Item $sysoFile).LastWriteTime))) {
        Write-Host "==> Generating Windows resource (.syso)..." -ForegroundColor Cyan
        go run github.com/tc-hib/go-winres@latest make --arch amd64
        if ($LASTEXITCODE -ne 0) {
            throw "go-winres failed with exit code $LASTEXITCODE"
        }
    }

    Write-Host "==> Running Go tests..." -ForegroundColor Cyan
    go test -count=1 -v ./...
    if ($LASTEXITCODE -ne 0) {
        throw "go test failed with exit code $LASTEXITCODE"
    }

    New-Item -ItemType Directory -Force -Path (Join-Path $repoRoot "dist") | Out-Null
    $outExe = Join-Path $repoRoot "dist\kuaichuan.exe"

    # Stop any stale running instance of dist\kuaichuan.exe (and bundled adb.exe) before linking.
    $hadRunning = $false
    Get-Process -Name "kuaichuan" -ErrorAction SilentlyContinue | Where-Object {
        $_.Path -eq $outExe
    } | ForEach-Object {
        $hadRunning = $true
        Write-Host "==> Stopping stale running kuaichuan.exe (PID $($_.Id))..." -ForegroundColor Yellow
        Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue
    }
    if ($hadRunning) {
        $bundledAdb = Join-Path $env:APPDATA "Kuaichuan\tools\adb.exe"
        Get-Process -Name "adb" -ErrorAction SilentlyContinue | Where-Object {
            $_.Path -eq $bundledAdb
        } | ForEach-Object {
            Write-Host "==> Stopping stale Kuaichuan adb.exe (PID $($_.Id))..." -ForegroundColor Yellow
            Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue
        }
    }
    Start-Sleep -Milliseconds 300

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
