# Kept for muscle memory: builds the client bundle and installs it. The real work is in
# tools\build-client.ps1 (one stamped build of client, controller and tray) and tools\install-client.ps1.
param([switch]$SkipTests, [switch]$NoConnect)
$ErrorActionPreference = 'Stop'
& "$PSScriptRoot\build-client.ps1" -SkipTests:$SkipTests
& "$PSScriptRoot\install-client.ps1" -NoConnect:$NoConnect
