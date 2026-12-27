# Installs ada from GitHub Releases on Windows.
#
#   irm https://ada.agi.li/install.ps1 | iex
#
# Environment:
#   ADA_VERSION      version to install, e.g. 0.2.0 (default: the latest release)
#   ADA_INSTALL_DIR  directory for ada.exe (default: %LOCALAPPDATA%\Programs\ada)
#   ADA_RELEASES_URL  alternate GitHub-compatible releases base URL
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"

$repo = "miantiao-me/ada"
$dir = if ($env:ADA_INSTALL_DIR) { $env:ADA_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "Programs\ada" }
# PROCESSOR_ARCHITEW6432 is the native CPU when this PowerShell runs emulated.
$arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$asset = switch ($arch) {
  "AMD64" { "ada-windows-x64.exe" }
  "ARM64" { "ada-windows-arm64.exe" }
  default { throw "ada install: unsupported CPU: $arch" }
}

$releases = if ($env:ADA_RELEASES_URL) { $env:ADA_RELEASES_URL.TrimEnd('/') } else { "https://github.com/$repo/releases" }
$base = if ($env:ADA_VERSION) { "$releases/download/v$($env:ADA_VERSION.TrimStart('v'))" } else { "$releases/latest/download" }

$tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("ada-install-" + [guid]::NewGuid())
$stage = $null
New-Item -ItemType Directory -Force $tmp | Out-Null
try {
  Invoke-WebRequest -UseBasicParsing "$base/checksums.txt" -OutFile "$tmp\checksums.txt"

  $sums = @{}
  foreach ($line in Get-Content -LiteralPath "$tmp\checksums.txt") {
    $f = -split $line
    if ($f.Count -ne 2) { continue }
    $name = $f[1] -replace '^\*', ''
    if ($name -cne $asset -and $name -cne "$asset.gz") { continue }
    if ($sums.ContainsKey($name)) { throw "ada install: checksum mismatch for $name" }
    $sums[$name] = $f[0]
  }
  if (-not $sums[$asset]) { throw "ada install: checksums.txt has no entry for $asset" }
  $download = if ($sums["$asset.gz"]) { "$asset.gz" } else { $asset }
  Write-Host "Downloading $base/$download"
  Invoke-WebRequest -UseBasicParsing "$base/$download" -OutFile "$tmp\$download"
  if ($download -ne $asset) {
    if ((Get-FileHash -Algorithm SHA256 -LiteralPath "$tmp\$download").Hash -ne $sums[$download]) {
      throw "ada install: checksum mismatch for $download"
    }
    $stream = [IO.File]::OpenRead("$tmp\$download")
    $gzip = $null
    try {
      $gzip = [IO.Compression.GZipStream]::new($stream, [IO.Compression.CompressionMode]::Decompress)
      $output = [IO.File]::Create("$tmp\$asset")
      try { $gzip.CopyTo($output) } finally { $output.Dispose() }
    } finally {
      if ($gzip) { $gzip.Dispose() }
      $stream.Dispose()
    }
  }
  if ((Get-FileHash -Algorithm SHA256 -LiteralPath "$tmp\$asset").Hash -ne $sums[$asset]) {
    throw "ada install: checksum mismatch for $asset"
  }

  New-Item -ItemType Directory -Force $dir | Out-Null
  $dir = (Resolve-Path -LiteralPath $dir).ProviderPath
  $exe = Join-Path $dir "ada.exe"
  if (Test-Path -LiteralPath $exe -PathType Container) { throw "ada install: $exe is a directory" }
  $backup = "$exe.old"
  $hadExe = Test-Path -LiteralPath $exe
  if ($hadExe -and (Test-Path -LiteralPath $backup -PathType Container)) { throw "ada install: $backup is a directory" }
  $stage = Join-Path $dir (".ada-install-" + [guid]::NewGuid())
  New-Item -ItemType Directory $stage | Out-Null
  $staged = Join-Path $stage $asset
  Move-Item -LiteralPath "$tmp\$asset" -Destination $staged
  # A running ada.exe cannot be overwritten, but it can be renamed.
  if ($hadExe) { Move-Item -Force -LiteralPath $exe -Destination $backup }
  try {
    Move-Item -Force -LiteralPath $staged -Destination $exe
  } catch {
    if ($hadExe) { Move-Item -Force -LiteralPath $backup -Destination $exe }
    throw
  }
  Write-Host "Installed $(& $exe --version) to $exe"
} finally {
  if ($stage) { Remove-Item -Recurse -Force -LiteralPath $stage -ErrorAction SilentlyContinue }
  Remove-Item -Recurse -Force -LiteralPath $tmp -ErrorAction SilentlyContinue
}

$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (-not (($userPath -split ";") -contains $dir)) {
  [Environment]::SetEnvironmentVariable("Path", ($(if ($userPath) { "$userPath;" } else { "" }) + $dir), "User")
  Write-Host "Added $dir to your PATH; open a new terminal to use ada."
}
if (-not (($env:Path -split ";") -contains $dir)) {
  $env:Path = if ($env:Path) { "$env:Path;$dir" } else { $dir }
}
Write-Host "ada keeps itself up to date (ada update; set `"auto_update`": false in config to stop)."
Write-Host "Tip: install Git for Windows so the agent's shell tool runs bash; otherwise it uses PowerShell."
