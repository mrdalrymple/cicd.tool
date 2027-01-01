# Starts a dev workspace's data afresh, for example after the database schema
# changed: deletes its database and the stage outputs of its builds. Packages,
# credentials, clones and config.yaml stay. Stop the server first.
param(
    # Ask for confirmation before deleting. Off by default for speed.
    [switch]$Prompt,

    # Clean the workspace of dev.ps1 -Kubernetes instead of the local one.
    [switch]$Kubernetes
)

$ErrorActionPreference = 'Stop'

$name = 'local'
if ($Kubernetes) { $name = 'kubernetes' }
$workspace = Join-Path (Join-Path $PSScriptRoot '.dev') $name

# The database comes first: Windows does not delete it while a server has it
# open, and then nothing else may be deleted either.
$found = @('data.db', 'data.db-journal', 'artifacts' |
    ForEach-Object { Join-Path $workspace $_ } |
    Where-Object { Test-Path -LiteralPath $_ })
if ($found.Count -eq 0) {
    Write-Host "Nothing to clean in $workspace."
    return
}

if ($Prompt) {
    $found | ForEach-Object { Write-Host "  $_" }
    if ((Read-Host 'Delete these? [y/N]') -notin @('y', 'yes')) {
        Write-Host 'Cancelled.'
        return
    }
}

foreach ($path in $found) {
    try {
        Remove-Item -LiteralPath $path -Recurse -Force
    }
    catch {
        throw "Could not delete $path. Is the server still running? Stop it and try again. ($($_.Exception.Message))"
    }
    Write-Host "Deleted $path"
}
