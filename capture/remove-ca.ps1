# remove-ca.ps1 — remove mitmproxy's CA from the current user's root store.
# Run this when you are done capturing. Leaving a mitm CA trusted is a
# security liability: anything that can write to the mitm CA key could sign
# certificates your browser and the Capy client would accept.

$ErrorActionPreference = 'Stop'

Write-Host "Removing any mitmproxy CA from CurrentUser\Root ..."
$found = $false
certutil -user -store Root | Select-String -Pattern 'mitmproxy' -SimpleMatch | ForEach-Object {
    $found = $true
    Write-Host "  found: $($_.Line.Trim())"
}

if (-not $found) {
    Write-Host "Nothing to remove."
    exit 0
}

# Delete by the CA's common name. mitmproxy names it "mitmproxy".
certutil -user -delstore Root "mitmproxy"
if ($LASTEXITCODE -ne 0) {
    Write-Warning "certutil -delstore returned $LASTEXITCODE; check the store manually."
}

Write-Host "Done. Verify with:"
Write-Host "  certutil -user -store Root | Select-String mitmproxy"
