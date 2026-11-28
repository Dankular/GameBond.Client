# Installs the client bundle built by build-client.ps1: stops everything, swaps all components
# together (one .prev copy each for rollback), registers the tray for login, starts the client and
# the tray, and checks that what is running is the build that was installed. Stale binaries are
# moved to build\archive, never deleted. Use -Rollback to put the .prev bundle back.
param([switch]$Rollback, [switch]$NoConnect)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
# The LAN bridge needs promiscuous mode, which Windows only grants to an elevated process; a client
# started from a normal shell loses DHCP and unicast for every LAN device. Re-run elevated (UAC).
$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
  # Never re-launch more than once: if the elevated copy still is not admin (UAC suppressed or
  # unavailable), stop instead of recursing.
  if ($env:GAMEBOND_ELEVATION_ATTEMPT -eq '1') { throw 'elevation did not produce an administrator process; run this script from an Administrator PowerShell' }
  # Preferred: a scheduled task registered once from an admin session (see below) runs this script with
  # highest privileges, so any shell can deploy without a UAC prompt.
  if (-not $Rollback -and -not $NoConnect -and (Get-ScheduledTask -TaskName GameBondInstall -ErrorAction SilentlyContinue)) {
    $log = Join-Path $root '.runtime\install.log'; Remove-Item $log -ErrorAction SilentlyContinue
    Start-ScheduledTask -TaskName GameBondInstall
    $end = (Get-Date).AddSeconds(180)
    while ((Get-Date) -lt $end -and -not ((Test-Path $log) -and (Select-String -Path $log -Pattern '__INSTALL_DONE__' -Quiet))) { Start-Sleep -Milliseconds 500 }
    if (Test-Path $log) { Get-Content $log | Where-Object { $_ -notmatch '__INSTALL_DONE__' }; exit $(if (Select-String -Path $log -Pattern '__INSTALL_DONE__ 0' -Quiet) { 0 } else { 1 }) }
    throw 'GameBondInstall task produced no log within 180s'
  }
  $a = @(); if ($Rollback) { $a += '-Rollback' }; if ($NoConnect) { $a += '-NoConnect' }
  & "$PSScriptRoot\elevate.ps1" -TimeoutSec 300 -Command "`$env:GAMEBOND_ELEVATION_ATTEMPT='1'; & '$PSCommandPath' $($a -join ' ')"
  exit $LASTEXITCODE
}
Set-Location $root
if ($env:GAMEBOND_VIA_TASK -eq '1') { New-Item -ItemType Directory -Force (Join-Path $root '.runtime') | Out-Null; Start-Transcript -Path (Join-Path $root '.runtime\install.log') -Force | Out-Null }
try {
  $me = (Get-Process -Id $PID).Path
  $act = New-ScheduledTaskAction -Execute $me -Argument "-NoProfile -ExecutionPolicy Bypass -Command `"`$env:GAMEBOND_VIA_TASK='1'; & '$PSCommandPath'; Write-Output ('__INSTALL_DONE__ ' + `$LASTEXITCODE)`""
  $pr = New-ScheduledTaskPrincipal -UserId "$env:USERDOMAIN\$env:USERNAME" -LogonType Interactive -RunLevel Highest
  Register-ScheduledTask -TaskName GameBondInstall -Action $act -Principal $pr -Force | Out-Null
} catch { Write-Warning "could not register the GameBondInstall task: $($_.Exception.Message)" }
$b = Join-Path $root 'build'
$t0 = [DateTime]::UtcNow
function Lap($n) { Write-Output ('  {0,6:N0} ms {1}' -f ([DateTime]::UtcNow - $t0).TotalMilliseconds, $n) }
function WaitFor($cond, $ms) { $end = [DateTime]::UtcNow.AddMilliseconds($ms); while (-not (& $cond) -and [DateTime]::UtcNow -lt $end) { Start-Sleep -Milliseconds 20 } }
function Version($exe, $arg) {
  $tmp = New-TemporaryFile
  Start-Process -FilePath $exe -ArgumentList $arg -Wait -NoNewWindow -RedirectStandardOutput $tmp.FullName
  $v = (Get-Content $tmp.FullName -Raw -ErrorAction SilentlyContinue); Remove-Item $tmp.FullName -Force
  if ($v) { $v.Trim() } else { 'unstamped' }
}

$bundle = @('gamebond-native-client', 'gamebond-desktopctl', 'gamebond-widget')
$suffix = if ($Rollback) { 'prev' } else { 'new' }
foreach ($n in $bundle) {
  if (-not (Test-Path "$b\$n.$suffix.exe")) { throw "$n.$suffix.exe is missing; run tools\build-client.ps1 first" }
}
# Every component of the bundle must be the same build before anything is stopped.
$ids = $bundle | ForEach-Object { Version "$b\$_.$suffix.exe" $(if ($_ -eq 'gamebond-desktopctl') { 'version' } else { '-version' }) } | Select-Object -Unique
if (-not $Rollback -and @($ids).Count -ne 1) { throw "the bundle mixes builds: $($ids -join ', ')" }
$commit = if ($Rollback) { $null } else { $ids | Select-Object -First 1 }
Write-Output "installing $commit ($suffix)"

& "$b\gamebond-desktopctl.exe" stop | Out-Null
Lap 'stop returned'
$names = 'gamebond-native-client', 'gamebond-netstack-attribution', 'ProxiFyre', 'gamebond-widget'
Get-Process $names -ErrorAction SilentlyContinue | Stop-Process -Force
WaitFor { -not (Get-Process $names -ErrorAction SilentlyContinue) } 3000
Lap 'processes exited'

if ($Rollback) {
  foreach ($n in $bundle) { Copy-Item -Force "$b\$n.prev.exe" "$b\$n.exe" }
} else {
  foreach ($n in $bundle) {
    if (Test-Path "$b\$n.exe") { Copy-Item -Force "$b\$n.exe" "$b\$n.prev.exe" }
    Move-Item -Force "$b\$n.new.exe" "$b\$n.exe"
  }
}
Lap 'bundle swapped'

# Everything else that used to pile up goes to build\archive (reversible).
$keep = @(); foreach ($n in $bundle) { $keep += "$n.exe", "$n.prev.exe", "$n.new.exe" }
$keep += 'gamebond-netstack-attribution.exe', 'gamebond-netstack-attribution.prev.exe', 'gamebond-internet-probe.exe', 'gamebond-adminctl.exe'
$stale = Get-ChildItem $b -Filter 'gamebond-*.exe' | Where-Object { $keep -notcontains $_.Name -and $_.Name -match '^gamebond-(native-client|widget|desktopctl|tray)' }
if ($stale) {
  New-Item -ItemType Directory -Force "$b\archive" | Out-Null
  $stale | ForEach-Object { Move-Item -Force $_.FullName "$b\archive\$($_.Name)" }
  Lap "archived $(@($stale).Count) stale binaries to build\archive"
}

# The tray starts at login from the same executable (the tray's own Autostart toggle writes this value too).
$run = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$value = '"{0}" -root "{1}"' -f "$b\gamebond-widget.exe", $root
if ((Get-ItemProperty $run -ErrorAction SilentlyContinue).GameBondTray -ne $value) {
  Set-ItemProperty -Path $run -Name GameBondTray -Value $value
  Lap 'tray registered for login'
}

& "$b\gamebond-desktopctl.exe" ensure | Out-Null
Lap 'ensure returned'
WaitFor { (& "$b\gamebond-desktopctl.exe" status) -match '"ok":true' } 8000
Lap 'supervisor status ok'
if (-not $NoConnect) { & "$b\gamebond-desktopctl.exe" connect | Out-Null; Lap 'connect returned' }
Start-Process -FilePath "$b\gamebond-widget.exe" -ArgumentList '-root', ('"{0}"' -f $root) -WorkingDirectory $root
WaitFor { Get-Process gamebond-widget -ErrorAction SilentlyContinue } 5000
Lap 'tray started'

# Verify what is running is what was installed.
$status = "$root\.runtime\userspace-status.json"
if ($commit) { WaitFor { (Test-Path $status) -and ((Get-Content $status -Raw | ConvertFrom-Json).build.commit -eq $commit) } 15000 }
$running = $null; try { $running = (Get-Content $status -Raw | ConvertFrom-Json).build.commit } catch {}
$problems = @()
if ($commit -and $running -ne $commit) { $problems += "client reports build '$running', installed '$commit'" }
if (-not (Get-Process gamebond-widget -ErrorAction SilentlyContinue)) { $problems += 'tray is not running' }
# The tray must be bound to THIS workspace: a split -root path or a missing launch profile leaves a GUI that
# opens but cannot connect or show anything.
foreach ($f in 'configs\local-desktop.json', 'configs\local-client.json') { if (-not (Test-Path (Join-Path $root $f))) { $problems += "missing $f under $root" } }
$w = Get-CimInstance Win32_Process -Filter "Name='gamebond-widget.exe'" -ErrorAction SilentlyContinue
if ($w) {
  if (@($w).Count -ne 1) { $problems += "$(@($w).Count) tray processes running; there must be one" }
  foreach ($x in $w) { if ($x.CommandLine -and $x.CommandLine -notlike "*-root `"$root`"*") { $problems += "tray root is wrong: $($x.CommandLine)" } }
}
$log = Get-Content "$root\.runtime\supervisor.log" -Tail 800 -ErrorAction SilentlyContinue | Select-String 'l2_promiscuous_(on|failed)' | Select-Object -Last 1
if ($log -and $log.Line -match 'failed') { $problems += 'LAN bridge could not enable promiscuous mode (client not elevated)' }
if ($problems) { Write-Error ("install check failed: " + ($problems -join '; ')); exit 1 }
Write-Output "installed; LAN bridge promiscuous mode is on; build $(if ($commit) { $commit } else { 'rolled back' })"
