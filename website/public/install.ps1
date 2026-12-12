# Installs ada from GitHub Releases on Windows.
#
#   irm https://raw.githubusercontent.com/miantiao-me/ada/main/website/public/install.ps1 | iex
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
  Write-Host "Downloading $base/$asset"
  Invoke-WebRequest -UseBasicParsing "$base/$asset" -OutFile "$tmp\$asset"
  Invoke-WebRequest -UseBasicParsing "$base/checksums.txt" -OutFile "$tmp\checksums.txt"

  $want = $null
  foreach ($line in Get-Content -LiteralPath "$tmp\checksums.txt") {
    $f = -split $line
    if ($f.Count -eq 2 -and ($f[1] -ceq $asset -or $f[1] -ceq "*$asset")) {
      if ($want) { throw "ada install: checksum mismatch for $asset" }
      $want = $f[0].ToLower()
    }
  }
  if (-not $want) { throw "ada install: checksums.txt has no entry for $asset" }
  $got = (Get-FileHash -Algorithm SHA256 -LiteralPath "$tmp\$asset").Hash.ToLower()
  if ($got -ne $want) { throw "ada install: checksum mismatch for $asset" }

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
