# Logs link/speed/error changes of the LAN bridge adapter and the client bridge state to .runtime\adapter-watch.log
# (changes only, plus a heartbeat every 60 s). Read-only: it never changes the adapter.
param([string]$Name = 'Ethernet 5', [int]$HeartbeatSec = 60)
$root = Split-Path -Parent $PSScriptRoot
$log = Join-Path $root '.runtime\adapter-watch.log'
$status = Join-Path $root '.runtime\userspace-status.json'
function Log($m) { Add-Content -Path $log -Value ('{0:HH:mm:ss.fff} {1}' -f (Get-Date), $m) }
$prev = ''; $hb = Get-Date; $errPrev = 0; Log "watch start name=$Name"
while ($true) {
  try {
    $a = Get-NetAdapter -Name $Name -ErrorAction Stop
    $s = Get-NetAdapterStatistics -Name $Name -ErrorAction SilentlyContinue
    $err = [int64]($s.ReceivedDiscardedPackets + $s.ReceivedPacketErrors + $s.OutboundDiscardedPackets + $s.OutboundPacketErrors)
    $up = $null; try { $up = (Get-Content $status -Raw | ConvertFrom-Json).l2_bridge.up } catch {}
    $cur = "link=$($a.Status) speed=$($a.LinkSpeed) bridge_up=$up"
    if ($cur -ne $prev) { Log $cur; $prev = $cur }
    if ($err -gt $errPrev) { Log "errors +$($err - $errPrev) (total $err)" }
    $errPrev = $err
  } catch {
    $cur = "ADAPTER MISSING: $($_.Exception.Message.Split([char]10)[0])"
    if ($cur -ne $prev) { Log $cur; $prev = $cur }
  }
  if (((Get-Date) - $hb).TotalSeconds -ge $HeartbeatSec) { Log "ok $prev"; $hb = Get-Date }
  Start-Sleep -Seconds 1
}
