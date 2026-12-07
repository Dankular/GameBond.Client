# Reduce CPU load of the ASIX USB adapter driver (AxUsbEth.sys has no RSS, so its work
# lands on one core). Self-elevates, applies the settings, logs before/after.
param([string]$Name = 'Ethernet 4')

$log = Join-Path $PSScriptRoot '..\.runtime\tune-asix-adapter.log'
$log = [System.IO.Path]::GetFullPath($log)

$admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $admin) {
    Start-Process powershell -Verb RunAs -Wait -ArgumentList @('-NoProfile','-ExecutionPolicy','Bypass','-File',"`"$PSCommandPath`"",'-Name',"`"$Name`"")
    if (Test-Path $log) { Get-Content $log -Tail 40 } else { 'No log written (UAC declined?)' }
    exit
}

New-Item -ItemType Directory -Force (Split-Path $log) | Out-Null
Start-Transcript -Path $log -Force | Out-Null

$want = [ordered]@{
    'Interrupt Moderation Rate'    = 'High'
    'Large Send Offload V2 (IPv4)' = 'Disabled'
    'ARP Offload'                  = 'Disabled'
    'NS Offload'                   = 'Disabled'
}

"== before"
Get-NetAdapterAdvancedProperty -Name $Name -DisplayName ([string[]]$want.Keys) | Select-Object DisplayName, DisplayValue | Format-Table -AutoSize | Out-String

foreach ($k in $want.Keys) {
    try {
        Set-NetAdapterAdvancedProperty -Name $Name -DisplayName $k -DisplayValue $want[$k] -ErrorAction Stop
        "set '$k' = $($want[$k])"
    } catch {
        "FAILED '$k': $($_.Exception.Message)"
    }
}

# Property changes reset the adapter; wait for it to come back.
$deadline = (Get-Date).AddSeconds(30)
do { Start-Sleep 1; $up = (Get-NetAdapter -Name $Name).Status -eq 'Up' } until ($up -or (Get-Date) -gt $deadline)
"adapter status: $((Get-NetAdapter -Name $Name).Status) speed: $((Get-NetAdapter -Name $Name).LinkSpeed)"

"== after"
Get-NetAdapterAdvancedProperty -Name $Name -DisplayName ([string[]]$want.Keys) | Select-Object DisplayName, DisplayValue | Format-Table -AutoSize | Out-String

Stop-Transcript | Out-Null
