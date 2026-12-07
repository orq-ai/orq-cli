# Runs the advertised Windows one-liner against the published install.ps1 of the
# latest release (not this checkout's copy; test-install-ps1.ps1 covers that).
# Run with powershell and pwsh.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$dir = Join-Path ([IO.Path]::GetTempPath()) ("orq-installer-live-" + [Guid]::NewGuid().ToString('N'))
try {
  & ([scriptblock]::Create((irm https://github.com/orq-ai/orq-cli/releases/latest/download/install.ps1))) -NoSetup -NoModifyPath -InstallDir $dir
  $out = & (Join-Path $dir 'orq.exe') version -o json
  if ($LASTEXITCODE -ne 0) { throw "orq.exe version exited $LASTEXITCODE" }
  $info = ($out -join "`n") | ConvertFrom-Json
  if (-not $info.cli) { throw "orq.exe version printed no cli version: $out" }
  Write-Host "ok: installed orq $($info.cli)"
} finally {
  Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue
}
