<#
.SYNOPSIS
Installs Docker Engine inside a WSL 2 distro and makes it reachable from Windows, for the Linux half of cicd.

.DESCRIPTION
Run this from a normal (not Administrator) PowerShell, from the source checkout:

    powershell -ExecutionPolicy Bypass -File scripts\setup-docker-wsl.ps1

Linux containers on a Windows host run on a Docker Engine inside a WSL 2 distro.
This script:
  1. picks the WSL 2 distro (-Distro, else the default one; never Docker Desktop's own),
  2. turns on systemd in it if it is off, restarting the distro (it asks first),
  3. runs scripts/setup-docker.sh inside it as root with --listen-tcp, which installs
     Docker Engine if it is missing and makes it listen on 127.0.0.1:<Port> only.

It needs no Administrator rights, because it runs as root inside the distro, not on
Windows. WSL itself must already be installed; scripts\setup-docker.ps1 (Administrator)
does that. When this finishes, run `cicd setup docker`, which creates a Docker
context if none reaches the engine, and saves your settings. Safe to re-run.

The listening port is unauthenticated: any local process can control the engine. It
is bound to 127.0.0.1 only.

NOT YET RUN: this script has been syntax-checked but never run. The Linux script it
runs was dry-run in WSL. Use -DryRun first.

.PARAMETER Distro
WSL 2 distro to use. Defaults to the default WSL 2 distro.

.PARAMETER Port
Loopback TCP port for the engine. Default 2375; keep it equal to `cicd setup docker --port`.

.PARAMETER DryRun
Print what would be done and change nothing. A stopped distro is not started.
#>
[CmdletBinding()]
param(
    [string]$Distro = '',
    [ValidateRange(1, 65535)][int]$Port = 2375,
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'

function Say([string]$Message) { Write-Host "[setup-docker-wsl] $Message" }
function Would([string]$Message) { Write-Host "[setup-docker-wsl] would: $Message" }

# Runs a native command and returns its exit code and combined output. Windows
# PowerShell 5.1 turns a native command's stderr into a terminating error when
# $ErrorActionPreference is 'Stop', so relax it here and judge by the exit code.
function Invoke-Native([string]$File, [string[]]$Arguments, [string]$InputText = $null) {
    $previous = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        if ($null -ne $InputText) { $lines = $InputText | & $File @Arguments 2>&1 | ForEach-Object { "$_" } }
        else { $lines = & $File @Arguments 2>&1 | ForEach-Object { "$_" } }
        $code = $LASTEXITCODE
    } catch {
        return [pscustomobject]@{ ExitCode = 1; Output = $_.Exception.Message }
    } finally {
        $ErrorActionPreference = $previous
    }
    # wsl.exe writes UTF-16 for its own messages; dropping NUL characters leaves readable text.
    return [pscustomobject]@{ ExitCode = $code; Output = (($lines -join "`n") -replace "`0", '') }
}

if ($env:OS -ne 'Windows_NT') { throw 'This script is for Windows hosts. On Linux run scripts/setup-docker.sh.' }

$list = Invoke-Native 'wsl.exe' @('--list', '--verbose')
if ($list.ExitCode -ne 0) {
    throw "WSL is not available ($($list.Output.Trim())). In an Administrator PowerShell run: powershell -ExecutionPolicy Bypass -File scripts\setup-docker.ps1"
}

# NAME STATE VERSION, with * marking the default distro. Docker Desktop's own
# distros and WSL 1 distros cannot host the engine.
$candidates = @()
foreach ($line in ($list.Output -split "`n")) {
    $isDefault = $line.TrimStart().StartsWith('*')
    $fields = $line.Trim().TrimStart('*').Trim() -split '\s+'
    if ($fields.Count -ne 3 -or $fields[0] -eq 'NAME') { continue }
    if ($fields[0] -like 'docker-desktop*' -or $fields[2] -ne '2') { continue }
    $candidates += [pscustomobject]@{ Name = $fields[0]; State = $fields[1]; IsDefault = $isDefault }
}
if ($Distro) {
    $chosen = $candidates | Where-Object { $_.Name -eq $Distro } | Select-Object -First 1
    if (-not $chosen) { throw "WSL 2 distro '$Distro' was not found. Run 'wsl --list --verbose' to see what is installed." }
} else {
    $chosen = ($candidates | Where-Object { $_.IsDefault } | Select-Object -First 1)
    if (-not $chosen) { $chosen = $candidates | Select-Object -First 1 }
    if (-not $chosen) { throw "No WSL 2 Linux distro is installed. Install one with 'wsl --install -d Ubuntu', then run this again." }
}
$name = $chosen.Name
Say "Linux engine distro: $name ($($chosen.State.ToLower()))"

$linuxScript = Join-Path $PSScriptRoot 'setup-docker.sh'
if (-not (Test-Path $linuxScript)) { throw "$linuxScript was not found. Run this from the source checkout." }
$scriptText = (Get-Content -Raw -Path $linuxScript) -replace "`r", ''
# The script is copied into the distro and run from there by path. Feeding it to
# `bash -s` would hand every program it starts (apt, dpkg, the Docker installer)
# the rest of the script as their standard input, and would leave $0 as "bash".
# Arguments are kept free of spaces because wsl.exe re-parses its command line.
$remoteScript = '/tmp/cicd-setup-docker.sh'
$engineArgs = @('-d', $name, '-u', 'root', '--', 'bash', $remoteScript, '--yes', '--listen-tcp', "$Port")

if ($DryRun -and $chosen.State -ne 'Running') {
    Would "start $name and check that systemd is on (not done: a dry run does not start a stopped distro)"
    Would "run scripts/setup-docker.sh inside $name as root with --listen-tcp $Port"
    Say 'Dry run finished; nothing was changed.'
    return
}

# systemd must be running before the engine can be a service that listens on a port.
$initArgs = @('-d', $name, '-u', 'root', '--', 'ps', '-p', '1', '-o', 'comm=')
$init = Invoke-Native 'wsl.exe' $initArgs
if ($init.ExitCode -ne 0) { throw "Could not look inside $name`: $($init.Output.Trim())" }
if ($init.Output.Trim() -ne 'systemd') {
    if ($DryRun) {
        Would "turn on systemd in $name (add [boot] systemd=true to /etc/wsl.conf) and restart the distro"
    } else {
        $answer = Read-Host "systemd is off in '$name'. Turn it on (edits /etc/wsl.conf and restarts that distro)? [y/N]"
        if ($answer -notmatch '^(y|yes)$') { throw 'systemd is required for the Docker service. Nothing was changed.' }
        $enable = "grep -qs '^systemd *= *true' /etc/wsl.conf || printf '\n[boot]\nsystemd=true\n' >> /etc/wsl.conf"
        $edit = Invoke-Native 'wsl.exe' @('-d', $name, '-u', 'root', '--', 'bash', '-s') $enable
        if ($edit.ExitCode -ne 0) { throw "Could not edit /etc/wsl.conf in $name`: $($edit.Output.Trim())" }
        $stop = Invoke-Native 'wsl.exe' @('--terminate', $name)
        if ($stop.ExitCode -ne 0) { throw "Could not restart $name`: $($stop.Output.Trim())" }
        $init = Invoke-Native 'wsl.exe' $initArgs
        if ($init.Output.Trim() -ne 'systemd') { throw "systemd is still off in $name after a restart. Check /etc/wsl.conf." }
        Say 'systemd is on.'
    }
}

if ($DryRun) { $engineArgs += '--dry-run' }
Say "Running scripts/setup-docker.sh inside $name..."
$copy = Invoke-Native 'wsl.exe' @('-d', $name, '-u', 'root', '--', 'tee', $remoteScript) $scriptText
if ($copy.ExitCode -ne 0) { throw "Could not copy the setup script into $name`: $($copy.Output.Trim())" }
$result = Invoke-Native 'wsl.exe' $engineArgs
[void](Invoke-Native 'wsl.exe' @('-d', $name, '-u', 'root', '--', 'rm', '-f', $remoteScript))
if ($result.Output.Trim()) { Write-Host $result.Output.TrimEnd() }
if ($result.ExitCode -ne 0) { throw "Setting up Docker in $name failed (exit $($result.ExitCode)). The message above says why." }

if ($DryRun) { Say 'Dry run finished; nothing was changed.'; return }
Say "Done. Next: cicd setup docker"
