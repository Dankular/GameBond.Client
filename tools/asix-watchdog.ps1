# Keeps the ASIX bridge adapter alive: if it stays down (not Up/Connected) it is reset.
# Runs as SYSTEM from the GameBondAsixWatchdog task. Gives up for a while after 3 resets in 10 minutes
# (a cable that is really unplugged must not cause a reset loop).
param([string]$Name = 'Ethernet 4', [int]$DownSeconds = 20, [int]$PollSeconds = 5)
$log = Join-Path (Split-Path -Parent $PSScriptRoot) '.runtime\asix-watchdog.log'
function Log($m) { try { Add-Content -Path $log -Value ('{0:yyyy-MM-dd HH:mm:ss} {1}' -f (Get-Date), $m) } catch {} }
Log "watchdog started for '$Name' (down>${DownSeconds}s => reset)"
$downSince = $null; $resets = @()
while ($true) {
  Start-Sleep -Seconds $PollSeconds
  try {
    $a = Get-NetAdapter -Name $Name -ErrorAction Stop
    $ok = ($a.Status -eq 'Up')
    if ($ok) { if ($downSince) { Log ("link restored after {0:N0}s (status {1}, {2})" -f ((Get-Date) - $downSince).TotalSeconds, $a.Status, $a.LinkSpeed) }; $downSince = $null; continue }
    if (-not $downSince) { $downSince = Get-Date; Log "link down (status $($a.Status))"; continue }
    if (((Get-Date) - $downSince).TotalSeconds -lt $DownSeconds) { continue }
    $resets = @($resets | Where-Object { $_ -gt (Get-Date).AddMinutes(-10) })
    if ($resets.Count -ge 3) { continue }   # back off; keep watching
    $resets += Get-Date
    Log "down >${DownSeconds}s, resetting adapter (reset $($resets.Count)/3 in window)"
    try { if ($a.Status -eq 'Disabled') { Enable-NetAdapter -Name $Name -Confirm:$false } else { Restart-NetAdapter -Name $Name -Confirm:$false } } catch { Log "reset failed: $($_.Exception.Message)" }
    $downSince = Get-Date   # re-arm: wait another full interval before the next attempt
  } catch { Log "poll error: $($_.Exception.Message)" }
}
