# Builds every client component from the current tree with ONE commit stamp, so the client, the
# controller and the tray/widget are always the same build. Output: build\*.new.exe (install-client.ps1
# swaps them in). Fails if any component does not report the stamp it was built with.
param([switch]$SkipTests)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root
$env:GOFLAGS = '-buildvcs=false'

$commit = (git -c safe.directory='*' rev-parse --short=8 HEAD).Trim()
if ((git -c safe.directory='*' status --porcelain -- native-edge configs tools contract 2>$null | Measure-Object).Count -gt 0) { $commit += '-dirty' }
$stamp = "-X gamebond.local/nativeedge/buildinfo.Commit=$commit -X gamebond.local/nativeedge/buildinfo.Built=$((Get-Date).ToUniversalTime().ToString('s'))Z"

if (-not $SkipTests) {
  Write-Output 'tests: client packages that gate a swap'
  Push-Location native-edge
  go test ./gvisorlink/ ./lan/ ./client/ ./cmd/client/ ./tray/ ./cmd/tray/ -count=1
  if ($LASTEXITCODE -ne 0) { Pop-Location; throw 'tests failed; nothing was built' }
  Pop-Location
}

$components = @(
  @{ Name = 'gamebond-native-client'; Pkg = './cmd/client'; Gui = $false },
  @{ Name = 'gamebond-desktopctl';    Pkg = './cmd/desktopctl'; Gui = $false },
  @{ Name = 'gamebond-widget';        Pkg = './cmd/tray'; Gui = $true }
)
foreach ($c in $components) {
  $ld = $stamp; if ($c.Gui) { $ld = "-H=windowsgui $stamp" }
  $out = "..\build\$($c.Name).new.exe"
  Write-Output "build $($c.Name) @ $commit"
  Push-Location native-edge
  go build -ldflags $ld -o $out $c.Pkg
  $rc = $LASTEXITCODE
  Pop-Location
  if ($rc -ne 0) { throw "build of $($c.Name) failed" }
  $tmp = New-TemporaryFile
  $arg = if ($c.Name -eq 'gamebond-desktopctl') { 'version' } else { '-version' }
  Start-Process -FilePath "build\$($c.Name).new.exe" -ArgumentList $arg -Wait -NoNewWindow -RedirectStandardOutput $tmp.FullName
  $got = (Get-Content $tmp.FullName -Raw).Trim()
  Remove-Item $tmp.FullName -Force
  if ($got -ne $commit) { throw "$($c.Name) reports '$got', expected '$commit'" }
}
Set-Content -Path build\.build-commit -Value $commit -NoNewline
Write-Output "built client bundle $commit; run tools\install-client.ps1 to swap it in"
