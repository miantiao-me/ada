param([Parameter(Mandatory)][string] $AssetPath)

$ErrorActionPreference = "Stop"
$payload = (Resolve-Path -LiteralPath $AssetPath).Path
$asset = Split-Path -Leaf $payload
$checksum = (Get-FileHash -Algorithm SHA256 -LiteralPath $payload).Hash
$manifest = "$checksum  $asset"
$env:ADA_VERSION = "v0.1.22"
$env:ADA_RELEASES_URL = "https://release.invalid/releases"
$installRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("Ada [install] " + [guid]::NewGuid())
$env:ADA_INSTALL_DIR = $installRoot
$base = "$env:ADA_RELEASES_URL/download/$env:ADA_VERSION"
$originalUserPath = [Environment]::GetEnvironmentVariable("Path", "User")
$originalProcessPath = $env:Path

function Invoke-WebRequest {
  param([switch] $UseBasicParsing, [string] $Uri, [string] $OutFile)
  switch -CaseSensitive ($Uri) {
    "$base/$asset" {
      if ($manifest.Contains(".gz")) { throw "expected a compressed download" }
      Copy-Item -LiteralPath $payload -Destination $OutFile
    }
    "$base/$asset.gz" { Copy-Item -LiteralPath "$payload.gz" -Destination $OutFile }
    "$base/checksums.txt" { Set-Content -LiteralPath $OutFile -Encoding ascii $manifest }
    default { throw "unexpected request: $Uri" }
  }
}

$exe = Join-Path $env:ADA_INSTALL_DIR "ada.exe"
$backup = "$exe.old"
$marker = Join-Path $backup "marker"
try {
  New-Item -ItemType Directory -Force $backup | Out-Null
  Set-Content -LiteralPath $exe "previous executable"
  Set-Content -LiteralPath $marker "existing backup directory"

  $failure = $null
  try { & "$PSScriptRoot/../website/public/install.ps1" } catch { $failure = $_ }
  if ($failure.Exception.Message -cne "ada install: $backup is a directory") {
    throw "expected the installer to reject the backup directory, got: $failure"
  }
  if ((Get-Content -LiteralPath $exe) -cne "previous executable" -or
      (Get-Content -LiteralPath $marker) -cne "existing backup directory" -or
      @(Get-ChildItem -LiteralPath $env:ADA_INSTALL_DIR -Force).Count -ne 2 -or
      @(Get-ChildItem -LiteralPath $backup -Force).Count -ne 1) {
    throw "the failed install changed existing files or left staging behind"
  }
  Write-Host "installer kept the existing executable and backup directory"

  $packed = (Get-FileHash -Algorithm SHA256 -LiteralPath "$payload.gz").Hash
  $manifest = "$checksum  $asset`n$('0' * 64)  $asset.gz"
  $failure = $null
  try { & "$PSScriptRoot/../website/public/install.ps1" } catch { $failure = $_ }
  if ($failure.Exception.Message -cne "ada install: checksum mismatch for $asset.gz" -or
      (Get-Content -LiteralPath $exe) -cne "previous executable") {
    throw "expected a bad gzip checksum to preserve the installed binary, got: $failure"
  }
  $manifest = "$checksum  $asset`n$packed  $asset.gz"
  Push-Location -LiteralPath $installRoot
  try {
    $env:ADA_INSTALL_DIR = "relative [install]"
    & "$PSScriptRoot/../website/public/install.ps1"
    $absoluteDir = (Resolve-Path -LiteralPath $env:ADA_INSTALL_DIR).ProviderPath

    # A shell opened before installation lacks the entry already saved for the user.
    $env:Path = $originalProcessPath
    & "$PSScriptRoot/../website/public/install.ps1"
  } finally {
    Pop-Location
  }
  if (($env:Path -split ";") -notcontains $absoluteDir -or
      ([Environment]::GetEnvironmentVariable("Path", "User") -split ";") -notcontains $absoluteDir -or
      (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $absoluteDir "ada.exe")).Hash -cne $checksum) {
    throw "expected the verified executable and an absolute directory on both PATHs"
  }
  Write-Host "relative installation and reinstall make ada available from another directory"
} finally {
  $env:Path = $originalProcessPath
  [Environment]::SetEnvironmentVariable("Path", $originalUserPath, "User")
  Remove-Item -LiteralPath $installRoot -Recurse -Force -ErrorAction SilentlyContinue
}
