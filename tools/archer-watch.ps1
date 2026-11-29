# Passive recorder: timestamps when a LAN device (default: the Archer) goes quiet on the bridge or
# re-requests DHCP, next to the client's line states and exit, so a drop can be matched to its cause.
# Reads only the client's published files; sends nothing.
param(
  [string]$Root = 'D:\Dev Proj\Speedify',
  [string]$Name = 'Archer',
  [double]$QuietSecs = 10
)
$log = Join-Path $Root '.runtime\archer-watch.log'
$status = Join-Path $Root '.runtime\userspace-status.json'
$stack = Join-Path $Root '.runtime\stack-view.json'
function Log($m) { Add-Content -Path $log -Value ('{0} {1}' -f (Get-Date -Format 'HH:mm:ss.fff'), $m) }
function ReadJson($p) { try { Get-Content $p -Raw -ErrorAction Stop | ConvertFrom-Json } catch { $null } }
Log "watch started for $Name (quiet > ${QuietSecs}s is reported)"
$lines = ''; $exit = ''; $quiet = $false; $reqs = $null; $switches = $null
while ($true) {
  $u = ReadJson $status
  if ($u) {
    $cur = ($u.transport.paths | ForEach-Object { '{0}={1}' -f $_.name, $(if ($_.ready) { 'up' } else { 'DOWN' }) }) -join ' '
    if ($cur -ne $lines) { Log "LINES $cur"; $lines = $cur }
    if ($u.exit.active -ne $exit) { Log "EXIT $($u.exit.active)"; $exit = $u.exit.active }
    if ($null -ne $switches -and $u.exit.switches -ne $switches) { Log "EXIT-SWITCH count $($u.exit.switches): $($u.exit.last_reason)" }
    $switches = $u.exit.switches
    $b = $u.l2_bridge
    if ($b -and $b.up -eq $false) { Log 'BRIDGE down' }
  }
  $s = ReadJson $stack
  if ($s) {
    $d = $s.devices.devices | Where-Object { $_.name -eq $Name } | Select-Object -First 1
    if ($d) {
      $age = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds() - $d.last_seen
      if ($age -ge $QuietSecs -and -not $quiet) { $quiet = $true; Log "QUIET $Name no frames for ${age}s ($cur)" }
      elseif ($age -lt $QuietSecs -and $quiet) { $quiet = $false; Log "ACTIVE $Name frames again" }
      if ($null -ne $reqs -and $d.dhcp.request -gt $reqs) { Log "DHCP $Name requested again (total $($d.dhcp.request)) ($cur)" }
      $reqs = $d.dhcp.request
    }
  }
  Start-Sleep -Milliseconds 500
}
