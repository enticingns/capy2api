# restore-proxy.ps1 — emergency proxy restore.
#
# start-capture.ps1 restores on Ctrl+C, but if mitmdump crashed or the window
# was killed the system proxy can be left pointing at a dead port, which breaks
# all network access until fixed. Run this to recover.

$ErrorActionPreference = 'Stop'

$regPath = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings'
$statePath = Join-Path $PSScriptRoot '.proxy-state.json'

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
    Write-Host "Restored from $statePath"
} else {
    Set-ItemProperty -Path $regPath -Name ProxyEnable -Value 0 -Type DWord
    Write-Host "No saved state; disabled the system proxy outright."
}

if (-not ('CapyCapWinInet' -as [type])) {
    Add-Type -Namespace '' -Name 'CapyCapWinInet' -MemberDefinition @'
[System.Runtime.InteropServices.DllImport("wininet.dll", SetLastError = true)]
public static extern bool InternetSetOption(System.IntPtr hInternet, int dwOption, System.IntPtr lpBuffer, int dwBufferLength);
'@
}
[void][CapyCapWinInet]::InternetSetOption([IntPtr]::Zero, 39, [IntPtr]::Zero, 0)
[void][CapyCapWinInet]::InternetSetOption([IntPtr]::Zero, 37, [IntPtr]::Zero, 0)

Get-ItemProperty -Path $regPath | Select-Object ProxyEnable,ProxyServer,ProxyOverride | Format-List
