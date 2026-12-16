# fpcloud installer for Windows.
#
#   irm https://raw.githubusercontent.com/fogpipe/cloud-cli/main/install.ps1 | iex
#
# Env overrides:
#   FPCLOUD_VERSION      version to install (default: latest release), e.g. v0.57.0
#   FPCLOUD_INSTALL_DIR  install directory (default: %LOCALAPPDATA%\Programs\fpcloud)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$repo = 'fogpipe/cloud-cli'

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { throw "unsupported architecture: $env:PROCESSOR_ARCHITECTURE" }
}
$asset = "fpcloud-windows-$arch"

$version = $env:FPCLOUD_VERSION
if (-not $version) {
  $req = [Net.WebRequest]::Create("https://github.com/$repo/releases/latest")
  $req.AllowAutoRedirect = $false
  $res = $req.GetResponse()
  $version = ($res.Headers['Location'] -split '/')[-1]
  $res.Close()
  if (-not $version) { throw 'could not resolve the latest release' }
}
$base = "https://github.com/$repo/releases/download/$version"

$tmp = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
  Write-Host "Downloading fpcloud $version (windows/$arch)..."
  $bin = Join-Path $tmp 'fpcloud.exe'
  Invoke-WebRequest "$base/$asset" -OutFile $bin -UseBasicParsing
  $sum = Join-Path $tmp 'fpcloud.sha256'
  Invoke-WebRequest "$base/$asset.sha256" -OutFile $sum -UseBasicParsing
  $expected = ((Get-Content -Raw $sum) -split '\s+')[0]
  $actual = (Get-FileHash $bin -Algorithm SHA256).Hash
  if ($actual -ne $expected.ToUpper()) { throw "checksum verification failed" }
  Write-Host 'Checksum verified.'

  $dir = $env:FPCLOUD_INSTALL_DIR
  if (-not $dir) { $dir = Join-Path $env:LOCALAPPDATA 'Programs\fpcloud' }
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  Move-Item -Force $bin (Join-Path $dir 'fpcloud.exe')
} finally {
  Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not (($userPath -split ';') -contains $dir)) {
  [Environment]::SetEnvironmentVariable('Path', (@($userPath, $dir) | Where-Object { $_ }) -join ';', 'User')
  Write-Host "  Added $dir to your PATH. Open a new terminal to use it."
}
$env:Path = "$env:Path;$dir"

Write-Host ""
Write-Host "Installed fpcloud $version to $dir\fpcloud.exe"
Write-Host '  Next:  fpcloud login'
