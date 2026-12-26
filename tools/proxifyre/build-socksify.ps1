<#
.SYNOPSIS
  Builds the GameBond-patched socksify.dll from an upstream ProxiFyre checkout and stages it, with its
  manifest, in build\native-capture.stage (the client validates the manifest before using the DLL).

.DESCRIPTION
  1. git clone --branch <tag> --recurse-submodules https://github.com/wiresock/proxifyre.git <SourceDir>
  2. git apply tools\proxifyre\gamebond-owner-<version>.patch   (a patch is per upstream version; port it when upstream
     moves, as was done for 2.13.0: process_lookup.h now holds owner_identity)
  3. run this script. GSL headers and Boost (header-only) come from D:\vcpkg\packages and the GSL checkout named below.

  Swapping the result in is a separate, elevated step: copy the official release files into C:\Program Files\ProxiFyre,
  replace build\native-capture with the staged files, then run Start-ScheduledTask GameBondInstall.
#>
param(
  [Parameter(Mandatory)][string]$SourceDir,
  [Parameter(Mandatory)][string]$Patch,
  [string]$GslDir = 'D:\Dev Proj\Speedify\.runtime\research\GSL',
  [string]$VcpkgPackages = 'D:\vcpkg\packages'
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
$msbuild = 'C:\Program Files\Microsoft Visual Studio\2022\Professional\MSBuild\Current\Bin\MSBuild.exe'
$props = Join-Path ([IO.Path]::GetTempPath()) 'gamebond-socksify.props'
$inc = @("$GslDir\include") + (Get-ChildItem $VcpkgPackages -Directory -Filter 'boost-*_x64-windows-static-md' | ForEach-Object { "$($_.FullName)\include" })
"<Project xmlns=`"http://schemas.microsoft.com/developer/msbuild/2003`"><PropertyGroup><IncludePath>$($inc -join ';');`$(IncludePath)</IncludePath></PropertyGroup></Project>" | Set-Content $props -Encoding UTF8

Push-Location $SourceDir
try {
  & $msbuild socksify.sln -t:socksify -p:Configuration=Release -p:Platform=x64 "-p:ForceImportAfterCppProps=$props" -m -v:minimal -nologo
  if ($LASTEXITCODE -ne 0) { throw 'socksify build failed' }
  $dll = Join-Path $SourceDir 'bin\dll\x64\Release\socksify.dll'
  $stage = Join-Path $root 'build\native-capture.stage'
  New-Item -ItemType Directory -Force $stage | Out-Null
  Copy-Item -Force $dll "$stage\socksify.dll"
  $manifest = [ordered]@{
    schema = 1; feature = 'gamebond-owner-v1'; source_url = 'https://github.com/wiresock/proxifyre'
    source_commit = (git rev-parse HEAD).Trim(); gsl_commit = (git -C $GslDir rev-parse HEAD).Trim(); architecture = 'x64'
    patch_sha256 = (Get-FileHash $Patch -Algorithm SHA256).Hash.ToLower(); dll_sha256 = (Get-FileHash $dll -Algorithm SHA256).Hash.ToLower()
  }
  ($manifest | ConvertTo-Json) | Set-Content "$stage\manifest.json" -Encoding UTF8
  Write-Output "staged $stage (dll $($manifest.dll_sha256))"
} finally { Pop-Location }
