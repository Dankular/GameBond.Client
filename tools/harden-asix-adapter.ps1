# One-shot hardening of the ASIX bridge adapter: disables every Windows power-saving path that makes a
# USB NIC drop link, then registers + starts the auto-recover watchdog task. Self-elevates; log in .runtime.
param([string]$Name = 'Ethernet 4')
$root = Split-Path -Parent $PSScriptRoot
$log = Join-Path $root '.runtime\harden-asix-adapter.log'
$admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $admin) {
  Start-Process pwsh -Verb RunAs -Wait -ArgumentList @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', "`"$PSCommandPath`"", '-Name', "`"$Name`"")
  if (Test-Path $log) { Get-Content $log -Tail 40 } else { 'no log (UAC declined?)' }
  exit
}
Start-Transcript -Path $log -Force | Out-Null
$a = Get-NetAdapter -Name $Name
"adapter: $($a.InterfaceDescription) $($a.Status) $($a.LinkSpeed)"

# 1. NIC power management (selective suspend, wake/sleep-on-disconnect)
try { Set-NetAdapterPowerManagement -Name $Name -SelectiveSuspend Disabled -DeviceSleepOnDisconnect Disabled -NoRestart -ErrorAction Stop; 'set: SelectiveSuspend/DeviceSleepOnDisconnect disabled' } catch { "power mgmt: $($_.Exception.Message)" }

# 2. "Allow the computer to turn off this device" (MSPower_DeviceEnable) for the adapter's PnP device
try {
  $pnp = $a.PnPDeviceID
  Get-CimInstance -Namespace root\wmi -ClassName MSPower_DeviceEnable | Where-Object { $_.InstanceName -like ($pnp.Replace('\', '\\') + '*') -or $_.InstanceName -like "$pnp*" } | ForEach-Object {
    Set-CimInstance -InputObject $_ -Property @{ Enable = $false }; "set: turn-off-device disabled ($($_.InstanceName))" }
} catch { "MSPower_DeviceEnable: $($_.Exception.Message)" }

# 3. Driver-level energy saving options, whatever this driver calls them
Get-NetAdapterAdvancedProperty -Name $Name -ErrorAction SilentlyContinue | Where-Object { $_.DisplayName -match 'Green|Energy|EEE|Power Saving|Wake|Flow Control' -and $_.DisplayName -notmatch 'Wake on (Magic|Pattern)' } | ForEach-Object {
  $v = $_.ValidDisplayValues | Where-Object { $_ -match '^(Disabled|Off)$' } | Select-Object -First 1
  if ($v -and $_.DisplayValue -ne $v) { try { Set-NetAdapterAdvancedProperty -Name $Name -DisplayName $_.DisplayName -DisplayValue $v -NoRestart -ErrorAction Stop; "set: '$($_.DisplayName)' = $v" } catch { "FAILED '$($_.DisplayName)': $($_.Exception.Message)" } }
  else { "kept: '$($_.DisplayName)' = $($_.DisplayValue)" } }

# 4. USB selective suspend off system-wide for the active power scheme (AC and DC)
powercfg /setacvalueindex SCHEME_CURRENT 2a737441-1930-4402-8d77-b2bebba308a3 48e6b7a6-50f5-4782-a5d4-53bb8f07e226 0 | Out-Null
powercfg /setdcvalueindex SCHEME_CURRENT 2a737441-1930-4402-8d77-b2bebba308a3 48e6b7a6-50f5-4782-a5d4-53bb8f07e226 0 | Out-Null
powercfg /setactive SCHEME_CURRENT | Out-Null; 'set: USB selective suspend disabled in power scheme'

# 5. Auto-recover watchdog as a SYSTEM startup task
$pwsh = (Get-Process -Id $PID).Path
$act = New-ScheduledTaskAction -Execute $pwsh -Argument "-NoProfile -ExecutionPolicy Bypass -File `"$PSScriptRoot\asix-watchdog.ps1`" -Name `"$Name`""
$trg = New-ScheduledTaskTrigger -AtStartup
$set = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
$pr = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
Register-ScheduledTask -TaskName GameBondAsixWatchdog -Action $act -Trigger $trg -Settings $set -Principal $pr -Force | Out-Null
Stop-ScheduledTask -TaskName GameBondAsixWatchdog -ErrorAction SilentlyContinue
Start-ScheduledTask -TaskName GameBondAsixWatchdog
Start-Sleep 3; "watchdog task: $((Get-ScheduledTask -TaskName GameBondAsixWatchdog).State)"

# Apply the driver changes (one short adapter reset), wait for link
Restart-NetAdapter -Name $Name -Confirm:$false
$d = (Get-Date).AddSeconds(40); do { Start-Sleep 1 } until ((Get-NetAdapter -Name $Name).Status -eq 'Up' -or (Get-Date) -gt $d)
"final: $((Get-NetAdapter -Name $Name).Status) $((Get-NetAdapter -Name $Name).LinkSpeed)"
Stop-Transcript | Out-Null
