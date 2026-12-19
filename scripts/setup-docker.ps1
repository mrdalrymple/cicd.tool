<#
.SYNOPSIS
Installs the Docker pieces cicd needs on a Windows host that does not use Docker Desktop.

.DESCRIPTION
Run this from an Administrator PowerShell, once:

    powershell -ExecutionPolicy Bypass -File scripts\setup-docker.ps1

A Windows host can build Linux and Windows containers at the same time:
  * Linux containers run on a Docker Engine inside WSL 2. This script makes sure
    WSL is installed. scripts\setup-docker-wsl.ps1 (no Administrator rights) then
    installs and configures the engine inside a WSL distro, and `cicd setup docker`
    creates the Docker context and saves your settings.
  * Windows containers run on a Docker Engine for Windows, installed here as the
    "cicd-docker" service, with its own named pipe and its own data directory under
    ProgramData, so it should not clash with Docker Desktop or another "docker" service.

It installs docker.exe and dockerd.exe from Docker's official static build, turns
on the Windows "Containers" and "Hyper-V" features if they are off (a reboot may
be needed), and lets your user reach the engine through a local "docker-users"
group (sign out and back in afterwards). It changes nothing that is already in
place, so it is safe to re-run, for example after the reboot.

When it finishes, open a NEW terminal, run scripts\setup-docker-wsl.ps1 if you have
not set up the Linux engine yet, then run `cicd setup docker`.

NOT YET RUN: this script has been syntax-checked but never run, on a clean Windows
machine or otherwise. The engine registration (--register-service with --group)
and the named-pipe access for non-administrators in particular are unverified.
Run it with -DryRun first to see what it would change.

.PARAMETER NoWindowsContainers
Install docker.exe only. Skips the Windows features, the group and the engine
service. Use it if you build Linux stages only.

.PARAMETER DryRun
Print what would be done and change nothing. Does not need Administrator rights.

.PARAMETER Version
Docker version to install, for example 29.10.2. Defaults to the newest published.

.PARAMETER Force
Download and install again even if docker.exe and dockerd.exe are already there.
#>
[CmdletBinding()]
param(
    [switch]$NoWindowsContainers,
    [switch]$DryRun,
    [string]$Version = '',
    [switch]$Force
)

$ErrorActionPreference = 'Stop'
$PipeName = 'cicd_engine'          # must match the named pipe `cicd setup docker` uses
$ServiceName = 'cicd-docker'       # must match the service name `cicd` starts when the engine is stopped
$GroupName = 'docker-users'
$InstallDir = Join-Path $env:ProgramFiles 'Docker'
$DataDir = Join-Path $env:ProgramData 'cicd-docker'   # this engine's images, containers and settings
$RebootNeeded = $false

function Say([string]$Message) { Write-Host "[setup-docker] $Message" }
function Would([string]$Message) { Write-Host "[setup-docker] would: $Message" }

# Runs a native command and returns its exit code and combined output. Windows
# PowerShell 5.1 turns a native command's stderr into a terminating error when
# $ErrorActionPreference is 'Stop' and stderr is redirected, so relax it here and
# judge success by the exit code instead.
function Invoke-Native([string]$File, [string[]]$Arguments) {
    $previous = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $lines = & $File @Arguments 2>&1 | ForEach-Object { "$_" }
        $code = $LASTEXITCODE
    } catch {
        return [pscustomobject]@{ ExitCode = 1; Output = $_.Exception.Message }
    } finally {
        $ErrorActionPreference = $previous
    }
    # wsl.exe writes UTF-16; dropping NUL characters leaves readable text.
    $text = (($lines -join "`n") -replace "`0", '')
    return [pscustomobject]@{ ExitCode = $code; Output = $text }
}

function Test-Elevated {
    $principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

if ($env:OS -ne 'Windows_NT') {
    throw 'This script is for Windows hosts. On Linux run scripts/setup-docker.sh.'
}
if (-not $DryRun -and -not (Test-Elevated)) {
    throw "This needs Administrator rights. Open PowerShell with 'Run as administrator' and run it again (or add -DryRun to preview)."
}
if ($DryRun) { Say 'Dry run: nothing will be changed.' }

# 1. WSL 2 hosts the Linux engine.
if ((Invoke-Native 'wsl.exe' @('--status')).ExitCode -eq 0) {
    Say 'WSL is installed.'
} elseif ($DryRun) {
    Would 'run: wsl --install --no-distribution (a reboot is needed afterwards)'
} else {
    Say 'Installing WSL...'
    $install = Invoke-Native 'wsl.exe' @('--install', '--no-distribution')
    if ($install.ExitCode -ne 0) { throw "wsl --install failed (exit $($install.ExitCode)): $($install.Output)" }
    $RebootNeeded = $true
}
$list = Invoke-Native 'wsl.exe' @('--list', '--quiet')
$distros = @()
if ($list.ExitCode -eq 0) {
    $distros = $list.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ -and $_ -notmatch '^docker-desktop' }
}
if (-not $distros) {
    Say 'No WSL Linux distro is installed yet. Install one with: wsl --install -d Ubuntu'
}

# 2. docker.exe (always) and dockerd.exe (for Windows containers).
$dockerExe = Join-Path $InstallDir 'docker.exe'
$dockerdExe = Join-Path $InstallDir 'dockerd.exe'
$haveBinaries = (Test-Path $dockerExe) -and ($NoWindowsContainers -or (Test-Path $dockerdExe))
if ($haveBinaries -and -not $Force) {
    Say "Docker binaries are already in $InstallDir."
} elseif ($DryRun) {
    Would "download Docker's static Windows build and copy docker.exe$(if (-not $NoWindowsContainers) { ', dockerd.exe' }) to $InstallDir"
} else {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    $base = 'https://download.docker.com/win/static/stable/x86_64'
    if (-not $Version) {
        $index = (Invoke-WebRequest -UseBasicParsing -Uri "$base/").Content
        $versions = [regex]::Matches($index, 'docker-(\d+\.\d+\.\d+)\.zip') | ForEach-Object { [version]$_.Groups[1].Value }
        if (-not $versions) { throw "Could not find a Docker version at $base/. Pass -Version." }
        $Version = ($versions | Sort-Object -Descending | Select-Object -First 1).ToString()
    }
    $work = Join-Path ([IO.Path]::GetTempPath()) ("docker-setup-" + [guid]::NewGuid())
    New-Item -ItemType Directory -Path $work | Out-Null
    try {
        $zip = Join-Path $work 'docker.zip'
        Say "Downloading Docker $Version..."
        Invoke-WebRequest -UseBasicParsing -Uri "$base/docker-$Version.zip" -OutFile $zip
        Expand-Archive -Path $zip -DestinationPath $work
        New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
        if ((Get-Service -Name $ServiceName -ErrorAction SilentlyContinue) -and (Get-Service $ServiceName).Status -eq 'Running') {
            Say 'Stopping the Docker service to replace its files...'
            Stop-Service -Name $ServiceName
        }
        $files = @('docker.exe')
        if (-not $NoWindowsContainers) { $files += @('dockerd.exe', 'containerd-shim-runhcs-v1.exe') }
        foreach ($file in $files) {
            $source = Join-Path (Join-Path $work 'docker') $file
            if (-not (Test-Path $source)) { throw "$file was not in the Docker $Version download." }
            Copy-Item -Path $source -Destination (Join-Path $InstallDir $file) -Force
        }
        Say "Installed Docker $Version to $InstallDir."
    } finally {
        Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
    }
}

# 3. Put docker.exe on the machine PATH so every new terminal finds it.
$machinePath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if (($machinePath -split ';') -contains $InstallDir) {
    Say "$InstallDir is already on the PATH."
} elseif ($DryRun) {
    Would "add $InstallDir to the machine PATH"
} else {
    [Environment]::SetEnvironmentVariable('Path', ($machinePath.TrimEnd(';') + ';' + $InstallDir), 'Machine')
    Say "Added $InstallDir to the PATH. Open a new terminal to use it."
}

if ($NoWindowsContainers) {
    Say 'Skipping Windows containers (-NoWindowsContainers).'
} else {
    # 4. Windows features. Containers needs Windows Pro, Enterprise or Education;
    #    Hyper-V is what Windows containers use for isolation on a client edition.
    foreach ($feature in @('Containers', 'Microsoft-Hyper-V-All')) {
        $state = $null
        try { $state = (Get-WindowsOptionalFeature -Online -FeatureName $feature -ErrorAction Stop).State } catch { }
        if ($state -eq 'Enabled') {
            Say "Windows feature $feature is on."
        } elseif ($DryRun) {
            Would "enable the Windows feature $feature (state now: $(if ($state) { $state } else { 'unknown, needs Administrator or this edition lacks it' }))"
        } elseif ($null -eq $state) {
            throw "The Windows feature '$feature' is not available. Windows containers need Windows Pro, Enterprise or Education (not Home). Re-run with -NoWindowsContainers if you only build Linux stages."
        } else {
            Say "Enabling the Windows feature $feature..."
            $result = Enable-WindowsOptionalFeature -Online -FeatureName $feature -All -NoRestart
            if ($result.RestartNeeded) { $RebootNeeded = $true }
        }
    }

    # 5. Let a non-Administrator user reach the engine's named pipe.
    $user = "$env:USERDOMAIN\$env:USERNAME"
    $group = $null
    try { $group = Get-LocalGroup -Name $GroupName -ErrorAction Stop } catch { }
    if (-not $group) {
        if ($DryRun) { Would "create the local group $GroupName" }
        else { New-LocalGroup -Name $GroupName -Description 'Users who can use the Docker engine' | Out-Null; Say "Created the local group $GroupName." }
    }
    $isMember = $false
    if ($group) { $isMember = [bool](Get-LocalGroupMember -Group $GroupName -ErrorAction SilentlyContinue | Where-Object { $_.Name -eq $user }) }
    if ($isMember) {
        Say "$user is already in $GroupName."
    } elseif ($DryRun) {
        Would "add $user to $GroupName (sign out and back in afterwards)"
    } else {
        Add-LocalGroupMember -Group $GroupName -Member $user
        Say "Added $user to $GroupName. Sign out and back in for it to apply."
    }

    # 6. The engine service. Features must be on first, so wait for the reboot if needed.
    $service = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($RebootNeeded) {
        Say 'Reboot needed before the engine can be registered; skipping it for now.'
    } elseif (-not (Test-Path $dockerdExe) -and -not $DryRun) {
        throw "dockerd.exe is missing from $InstallDir."
    } else {
        if (-not $service) {
            if ($DryRun) { Would "register dockerd as the '$ServiceName' service on pipe $PipeName for group $GroupName, with its data in $DataDir" }
            else {
                # Its own data root, exec root and config file keep this engine apart from
                # any other dockerd, which would otherwise share C:\ProgramData\docker.
                New-Item -ItemType Directory -Path $DataDir -Force | Out-Null
                $configFile = Join-Path $DataDir 'daemon.json'
                if (-not (Test-Path $configFile)) { Set-Content -Path $configFile -Value '{}' -Encoding Ascii }
                $register = Invoke-Native $dockerdExe @(
                    '--register-service', '--service-name', $ServiceName,
                    '-H', "npipe:////./pipe/$PipeName", '--group', $GroupName,
                    '--data-root', (Join-Path $DataDir 'data'), '--exec-root', (Join-Path $DataDir 'exec'),
                    '--config-file', $configFile)
                if ($register.ExitCode -ne 0) { throw "dockerd --register-service failed (exit $($register.ExitCode)): $($register.Output)" }
                Say "Registered the '$ServiceName' service."
            }
        } else {
            Say "The '$ServiceName' service is already registered."
        }
        $service = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
        if ($service -and $service.Status -eq 'Running') {
            Say 'The Docker service is running.'
        } elseif ($DryRun) {
            Would "start the '$ServiceName' service"
        } else {
            Start-Service -Name $ServiceName
            Say 'Started the Docker service.'
        }
        if (-not $DryRun) {
            $info = Invoke-Native $dockerExe @('-H', "npipe:////./pipe/$PipeName", 'info', '--format', '{{.OSType}}')
            if ($info.ExitCode -eq 0 -and $info.Output.Trim() -eq 'windows') { Say 'The Windows engine answers and serves Windows containers.' }
            else { Say "The engine did not answer yet ($($info.Output.Trim())). Check: Get-Service $ServiceName, and Get-EventLog -LogName Application -Newest 20." }
        }
    }
}

if ($DryRun) { Say 'Dry run finished; nothing was changed.'; return }
if ($RebootNeeded) {
    Say 'Restart Windows now, then run this script again to finish.'
    exit 3010
}
Say 'Done. Sign out and back in (for the group), open a new terminal, then run: cicd setup docker'
