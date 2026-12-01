# install-ca.ps1 — trust mitmproxy's CA for the current Windows user so
# Chromium (and therefore the Capy Electron client) accepts the intercepted
# TLS without a certificate warning.
#
# Run from an ordinary (non-elevated) shell: -user Root writes to the current
# user's root store, which is what Electron trusts by default on Windows.

$ErrorActionPreference = 'Stop'

$mitmDir = Join-Path $env:USERPROFILE '.mitmproxy'
$cer = Join-Path $mitmDir 'mitmproxy-ca-cert.cer'

if (-not (Test-Path $cer)) {
    # If mitmdump has never run it has no CA yet. Start it briefly so it
    # generates one, then stop it.
    Write-Host "No mitmproxy CA found at $cer"
    Write-Host "Starting mitmdump once to generate the CA..."
    $mitmdump = "$PSScriptRoot\..\..\_tools\mitmdump.exe"
    if (-not (Test-Path $mitmdump)) {
        $mitmdump = (Get-Command mitmdump.exe -ErrorAction SilentlyContinue).Source
    }
    if (-not $mitmdump) {
        throw "mitmdump.exe not found. Install mitmproxy first, or run it once manually."
    }
    $p = Start-Process -FilePath $mitmdump -ArgumentList '--listen-port','8899','--set','block_global=false' -PassThru -WindowStyle Hidden
    Start-Sleep -Seconds 4
    Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
    Start-Sleep -Seconds 1
}

if (-not (Test-Path $cer)) {
    throw "mitmproxy CA still missing; run mitmdump once and retry."
}

Write-Host "Installing CA into CurrentUser\Root ..."
certutil -user -addstore Root "$cer"
if ($LASTEXITCODE -ne 0) { throw "certutil failed with $LASTEXITCODE" }

Write-Host ""
Write-Host "Done. Verify with:"
Write-Host "  certutil -user -store Root | Select-String mitmproxy"
