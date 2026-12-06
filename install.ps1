<#
.SYNOPSIS
  Installs agentctl on Windows: downloads a release, verifies its SHA-256
  checksum and puts agentctl.exe in your user profile. No admin rights and no
  Go toolchain needed.

.DESCRIPTION
  Run from PowerShell (5.1 or 7):

    & ([scriptblock]::Create((irm https://raw.githubusercontent.com/ntkumar/agentctl/main/install.ps1)))

  Options go after the closing parenthesis, e.g. to also start it at every logon:

    & ([scriptblock]::Create((irm https://raw.githubusercontent.com/ntkumar/agentctl/main/install.ps1))) -Service

  Note: this Windows build serves the dashboard and the report API only. It does
  not discover processes yet (see the README).

.PARAMETER Version
  Release tag to install, such as v0.1.0. Default: the latest release.
  Environment: AGENTCTL_VERSION.

.PARAMETER InstallDir
  Where agentctl.exe goes. Default: %LOCALAPPDATA%\Programs\agentctl.
  Environment: AGENTCTL_INSTALL_DIR.

.PARAMETER Service
  Register a per-user Scheduled Task that starts agentctl at logon (no admin
  needed) and start it now.

.PARAMETER NoPath
  Do not add the install directory to your user PATH.

.PARAMETER Uninstall
  Remove the Scheduled Task, agentctl.exe and the PATH entry. Your config and
  token in %AppData%\agentctl are kept.

  Other environment variables: AGENTCTL_REPO (default ntkumar/agentctl),
  AGENTCTL_DOWNLOAD_BASE (default https://github.com/<repo>/releases).
#>
[CmdletBinding()]
param(
  [string]$Version = $(if ($env:AGENTCTL_VERSION) { $env:AGENTCTL_VERSION } else { 'latest' }),
  [string]$InstallDir = $(if ($env:AGENTCTL_INSTALL_DIR) { $env:AGENTCTL_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\agentctl' }),
  [switch]$Service,
  [switch]$NoPath,
  [switch]$Uninstall
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # the progress bar makes Invoke-WebRequest very slow on Windows PowerShell 5.1

$Repo = if ($env:AGENTCTL_REPO) { $env:AGENTCTL_REPO } else { 'ntkumar/agentctl' }
$Base = if ($env:AGENTCTL_DOWNLOAD_BASE) { $env:AGENTCTL_DOWNLOAD_BASE.TrimEnd('/') } else { "https://github.com/$Repo/releases" }
$TaskName = 'agentctl'

function Say($msg) { Write-Host $msg }
function Fail($msg) { throw $msg }

function Get-Arch {
  $a = $env:PROCESSOR_ARCHITEW6432 # set when a 32-bit PowerShell runs on 64-bit Windows
  if (-not $a) { $a = $env:PROCESSOR_ARCHITECTURE }
  switch ($a) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { Fail "unsupported CPU architecture '$a'" }
  }
}

function Get-LatestTag {
  # HEAD <releases>/latest redirects to <releases>/tag/vX.Y.Z; reading the final
  # URL avoids the rate-limited GitHub API.
  try {
    $req = [System.Net.HttpWebRequest]::Create("$Base/latest")
    $req.Method = 'HEAD'
    $req.UserAgent = 'agentctl-installer'
    $resp = $req.GetResponse()
    $uri = $resp.ResponseUri.AbsoluteUri
    $resp.Close()
  } catch {
    Fail "could not reach $Base/latest: $($_.Exception.Message)"
  }
  $tag = ($uri -split '/')[-1]
  if ($tag -notmatch '^v\d') { Fail "no published release found at $Base" }
  $tag
}

function Get-File($url, $dest) {
  try {
    Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $dest
  } catch {
    Fail "download failed: $url ($($_.Exception.Message))"
  }
}

function Test-TaskExists {
  if (-not (Get-Command Get-ScheduledTask -ErrorAction SilentlyContinue)) { return $false }
  [bool](Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue)
}

# A running agentctl.exe is locked by Windows and cannot be overwritten.
function Stop-Agentctl($exe) {
  if (Test-TaskExists) { Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue }
  Get-Process -Name agentctl -ErrorAction SilentlyContinue |
    Where-Object { $_.Path -eq $exe } |
    Stop-Process -Force -ErrorAction SilentlyContinue
  Start-Sleep -Milliseconds 300
}

function Add-ToUserPath($dir) {
  $cur = [Environment]::GetEnvironmentVariable('Path', 'User')
  $parts = @()
  if ($cur) { $parts = @($cur -split ';' | Where-Object { $_ }) }
  if ($parts | Where-Object { $_.TrimEnd('\') -ieq $dir.TrimEnd('\') }) { return $false }
  [Environment]::SetEnvironmentVariable('Path', (($parts + $dir) -join ';'), 'User')
  $env:Path = "$env:Path;$dir"
  $true
}

function Remove-FromUserPath($dir) {
  $cur = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (-not $cur) { return }
  $kept = @($cur -split ';' | Where-Object { $_ -and ($_.TrimEnd('\') -ine $dir.TrimEnd('\')) })
  [Environment]::SetEnvironmentVariable('Path', ($kept -join ';'), 'User')
}

function Register-AgentctlTask($exe) {
  $quoted = $exe -replace "'", "''"
  $user = "$env:USERDOMAIN\$env:USERNAME"
  # A console program started at logon would leave a window open, so it is launched hidden.
  $action = New-ScheduledTaskAction -Execute 'powershell.exe' `
    -Argument "-NoProfile -WindowStyle Hidden -Command `"& '$quoted' serve`""
  $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
  $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable
  $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
  Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Settings $settings `
    -Principal $principal -Description 'agentctl: local AI agent control center' -Force | Out-Null
}

function Invoke-Uninstall {
  $exe = Join-Path $InstallDir 'agentctl.exe'
  Stop-Agentctl $exe
  if (Test-TaskExists) {
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
    Say "Removed the '$TaskName' scheduled task"
  }
  if (Test-Path -LiteralPath $exe) { Remove-Item -LiteralPath $exe -Force; Say "Removed $exe" }
  # Only the directory we created, and only when empty: -InstallDir may be a shared folder.
  if ((Test-Path -LiteralPath $InstallDir) -and -not (Get-ChildItem -LiteralPath $InstallDir -Force)) {
    Remove-Item -LiteralPath $InstallDir -Force
  }
  Remove-FromUserPath $InstallDir
  Say 'agentctl is uninstalled. Your config and token are kept in %AppData%\agentctl.'
}

function Invoke-Install {
  $arch = Get-Arch
  $tag = $Version
  if ($tag -eq 'latest') { $tag = Get-LatestTag }
  if ($tag -notmatch '^v') { $tag = "v$tag" }
  $ver = $tag.Substring(1)
  $archive = "agentctl_${ver}_windows_${arch}.zip"

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ("agentctl-install-" + [Guid]::NewGuid().ToString('N'))
  New-Item -ItemType Directory -Path $tmp | Out-Null
  try {
    Say "Installing agentctl $tag (windows/$arch)"
    Get-File "$Base/download/$tag/$archive" (Join-Path $tmp $archive)
    Get-File "$Base/download/$tag/checksums.txt" (Join-Path $tmp 'checksums.txt')

    $want = $null
    foreach ($line in Get-Content -LiteralPath (Join-Path $tmp 'checksums.txt')) {
      $p = @($line.Trim() -split '\s+')
      if ($p.Count -ge 2 -and $p[1].TrimStart('*') -eq $archive) { $want = $p[0].ToLowerInvariant() }
    }
    if (-not $want) { Fail "$archive is not listed in checksums.txt" }
    $got = (Get-FileHash -LiteralPath (Join-Path $tmp $archive) -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($got -ne $want) { Fail "checksum mismatch for $archive (expected $want, got $got); refusing to install" }

    $extract = Join-Path $tmp 'x'
    # .NET directly: Expand-Archive is very slow on Windows PowerShell 5.1 and needs its own module.
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [System.IO.Compression.ZipFile]::ExtractToDirectory((Join-Path $tmp $archive), $extract)
    $src = Join-Path $extract 'agentctl.exe'
    if (-not (Test-Path -LiteralPath $src)) { Fail 'archive does not contain agentctl.exe' }

    $exe = Join-Path $InstallDir 'agentctl.exe'
    $hadTask = Test-TaskExists
    Stop-Agentctl $exe
    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Copy-Item -LiteralPath $src -Destination $exe -Force
    $shown = 'unknown'
    try { $shown = (& $exe version 2>$null | Select-Object -First 1) } catch { }
    Say "Installed $exe ($shown)"

    if (-not $NoPath) {
      if (Add-ToUserPath $InstallDir) { Say "Added $InstallDir to your user PATH (open a new terminal to pick it up)" }
    }
    if ($Service) {
      Register-AgentctlTask $exe
      Start-ScheduledTask -TaskName $TaskName
      Say "Scheduled task '$TaskName' registered: agentctl starts at every logon (and is running now)."
    } elseif ($hadTask) {
      Start-ScheduledTask -TaskName $TaskName # we stopped it to replace the binary
    }
    Say ''
    Say 'Run:  agentctl url      # prints the dashboard URL (http://127.0.0.1:7777/#token=...)'
    if (-not $Service) { Say '      agentctl          # starts the daemon in this window' }
  } finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
  }
}

try {
  $onWindows = $true
  if ($PSVersionTable.PSEdition -eq 'Core') { $onWindows = [bool]$IsWindows }
  if (-not $onWindows -and $env:AGENTCTL_ALLOW_NON_WINDOWS -ne '1') {
    Fail 'this installer is for Windows; on Linux and macOS use install.sh'
  }
  # Windows PowerShell 5.1 may default to TLS settings GitHub rejects.
  try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch { }

  if ($Uninstall) { Invoke-Uninstall } else { Invoke-Install }
} catch {
  Write-Host "install: $($_.Exception.Message)" -ForegroundColor Red
  if ($PSCommandPath) { exit 1 } else { $global:LASTEXITCODE = 1 }
}
