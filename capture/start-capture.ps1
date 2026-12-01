# start-capture.ps1 — one-shot Capy capture session.
#
# What it does
#   1. remembers your current Windows proxy settings
#   2. points the system proxy at mitmdump (127.0.0.1:8890)
#   3. runs mitmdump with capy_capture.py, intercepting only *.capy.ai
#   4. restores the proxy settings when you press Ctrl+C
#
# Traffic for any other host is tunnelled untouched (mitmproxy --allow-hosts),
# so unrelated apps keep working and their TLS is never decrypted.
#
# Usage
#   .\start-capture.ps1                 # direct egress
#   .\start-capture.ps1 -UpstreamProxy http://127.0.0.1:7890   # chain via Clash
#
param(
    [int]$Port = 8890,
    [string]$UpstreamProxy = "",
    [string]$OutRoot = (Join-Path $PSScriptRoot 'out'),
    [switch]$LaunchCapy
)

$ErrorActionPreference = 'Stop'

# --- locate mitmdump ---------------------------------------------------------
$mitmdump = Join-Path $PSScriptRoot '..\_tools\mitmdump.exe'
if (-not (Test-Path $mitmdump)) {
    $candidates = @(
        (Join-Path $env:USERPROFILE '.dsh\dsh-runtimes\dsh-primary-runtime\dependencies\python\Scripts\mitmdump.exe')
    )
    foreach ($c in $candidates) { if (Test-Path $c) { $mitmdump = $c; break } }
}
if (-not (Test-Path $mitmdump)) {
    $cmd = Get-Command mitmdump.exe -ErrorAction SilentlyContinue
    if ($cmd) { $mitmdump = $cmd.Source }
}
if (-not (Test-Path $mitmdump)) {
    throw "mitmdump.exe not found. Install it with: python -m pip install mitmproxy"
}

$addon = Join-Path $PSScriptRoot 'capy_capture.py'
if (-not (Test-Path $addon)) { throw "addon not found: $addon" }
New-Item -ItemType Directory -Force -Path $OutRoot | Out-Null

# --- save current proxy state ------------------------------------------------
$regPath = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings'
$statePath = Join-Path $PSScriptRoot '.proxy-state.json'

$prev = @{
    ProxyEnable   = (Get-ItemProperty -Path $regPath -Name ProxyEnable -ErrorAction SilentlyContinue).ProxyEnable
    ProxyServer   = (Get-ItemProperty -Path $regPath -Name ProxyServer -ErrorAction SilentlyContinue).ProxyServer
    ProxyOverride = (Get-ItemProperty -Path $regPath -Name ProxyOverride -ErrorAction SilentlyContinue).ProxyOverride
}
$prev | ConvertTo-Json | Set-Content -Path $statePath -Encoding UTF8
Write-Host "Saved previous proxy state to $statePath"
Write-Host ("  was: enable={0} server={1} override={2}" -f $prev.ProxyEnable, $prev.ProxyServer, $prev.ProxyOverride)

# --- set system proxy to mitmdump -------------------------------------------
Set-ItemProperty -Path $regPath -Name ProxyEnable   -Value 1 -Type DWord
Set-ItemProperty -Path $regPath -Name ProxyServer   -Value ("127.0.0.1:{0}" -f $Port) -Type String
Set-ItemProperty -Path $regPath -Name ProxyOverride -Value '<-loopback>;127.*;localhost' -Type String

# Notify WinINet / Chromium that the proxy changed (P/Invoke).
if (-not ('CapyCapWinInet' -as [type])) {
    Add-Type -Namespace '' -Name 'CapyCapWinInet' -MemberDefinition @'
[System.Runtime.InteropServices.DllImport("wininet.dll", SetLastError = true)]
public static extern bool InternetSetOption(System.IntPtr hInternet, int dwOption, System.IntPtr lpBuffer, int dwBufferLength);
'@
}
[void][CapyCapWinInet]::InternetSetOption([IntPtr]::Zero, 39, [IntPtr]::Zero, 0)  # SETTINGS_CHANGED
[void][CapyCapWinInet]::InternetSetOption([IntPtr]::Zero, 37, [IntPtr]::Zero, 0)  # REFRESH

Write-Host ""
Write-Host "System proxy -> 127.0.0.1:$Port" -ForegroundColor Green
Write-Host "Intercepting only *.capy.ai ; everything else is tunnelled."
Write-Host "Captures land in: $OutRoot"
Write-Host "Press Ctrl+C to stop and restore your proxy." -ForegroundColor Yellow
Write-Host ""

# --- run mitmdump, always restore on exit -----------------------------------
$args = @(
    '--listen-host', '127.0.0.1',
    '--listen-port', "$Port",
    '--allow-hosts', '.*capy\.ai.*',
    '--set', "capy_out=$OutRoot",
    '--set', 'block_global=false',
    '--set', 'console_eventlog_verbosity=info',
    '-s', $addon
)
if ($UpstreamProxy -ne "") {
    $args = @('--mode', "upstream:$UpstreamProxy") + $args
    Write-Host "Chaining upstream via $UpstreamProxy"
}

# --- optionally launch Capy with proxy env vars ----------------------------
# The REST API goes through Electron's `net` (Chromium stack) and therefore
# honors the system proxy we just set. Websocket / some Node-side transports
# do not, and only honor HTTP(S)_PROXY env vars. Launching Capy as our child
# with those vars set covers both paths in one shot.
if ($LaunchCapy) {
    $capyExe = Join-Path $env:LOCALAPPDATA 'Programs\Capy\Capy.exe'
    if (-not (Test-Path $capyExe)) {
        throw "Capy.exe not found at $capyExe (pass -LaunchCapy only if it is installed there)"
    }
    $proxyUrl = "http://127.0.0.1:$Port"
    $envNames = @('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy', 'NO_PROXY', 'no_proxy')
    $savedEnv = @{}
    foreach ($n in $envNames) { $savedEnv[$n] = [Environment]::GetEnvironmentVariable($n) }

    [Environment]::SetEnvironmentVariable('HTTP_PROXY',  $proxyUrl)
    [Environment]::SetEnvironmentVariable('HTTPS_PROXY', $proxyUrl)
    [Environment]::SetEnvironmentVariable('ALL_PROXY',   $proxyUrl)
    [Environment]::SetEnvironmentVariable('NO_PROXY',    'localhost,127.0.0.1')
    Start-Process -FilePath $capyExe
    Write-Host "Launched Capy ($capyExe) with HTTP(S)_PROXY=$proxyUrl"

    # Restore our own process env; the child already inherited copies.
    foreach ($n in $envNames) { [Environment]::SetEnvironmentVariable($n, $savedEnv[$n]) }
    Start-Sleep -Seconds 2
}

try {
    & $mitmdump @args
}
finally {
    Write-Host ""
    Write-Host "Restoring proxy settings..." -ForegroundColor Yellow
    if (Test-Path $statePath) {
        $saved = Get-Content $statePath -Raw | ConvertFrom-Json
        if ($null -ne $saved.ProxyEnable) {
            Set-ItemProperty -Path $regPath -Name ProxyEnable -Value ([int]$saved.ProxyEnable) -Type DWord
        } else {
            Set-ItemProperty -Path $regPath -Name ProxyEnable -Value 0 -Type DWord
        }
        if ($saved.ProxyServer) {
            Set-ItemProperty -Path $regPath -Name ProxyServer -Value $saved.ProxyServer -Type String
        }
        if ($saved.ProxyOverride) {
            Set-ItemProperty -Path $regPath -Name ProxyOverride -Value $saved.ProxyOverride -Type String
        }
        [void][CapyCapWinInet]::InternetSetOption([IntPtr]::Zero, 39, [IntPtr]::Zero, 0)
        [void][CapyCapWinInet]::InternetSetOption([IntPtr]::Zero, 37, [IntPtr]::Zero, 0)
        Write-Host "Proxy restored." -ForegroundColor Green
    }
}
