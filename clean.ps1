param(
    [Parameter(Position = 0)]
    [string]$Target = 'all',

    # Ask for confirmation before deleting. Off by default for speed.
    [switch]$Prompt
)

$ErrorActionPreference = 'Stop'

# Cleans up development state in the dev workspace (.dev/workspace).
# Add a new cleanup by writing a Clear-<Name> function and a switch case below.

$devRoot = Join-Path $PSScriptRoot '.dev'
$workspace = Join-Path $devRoot 'workspace'
$executable = Join-Path $devRoot 'bin/cicd.exe'

function Clear-Builds {
    # Deletes all completed build runs and their stored artifacts. Active runs
    # are preserved by the tool itself.
    param([bool]$SkipPrompt)

    if (-not (Test-Path -LiteralPath $executable -PathType Leaf)) {
        throw "cicd.exe not found at $executable. Run tool\build.ps1 first."
    }
    if (-not (Test-Path -LiteralPath $workspace -PathType Container)) {
        throw "Dev workspace not found at $workspace. Run tool\dev.ps1 to create it."
    }

    $arguments = @('-w', $workspace, 'runs', 'clear')
    if ($SkipPrompt) {
        $arguments += '--yes'
    }

    & $executable @arguments
    if ($LASTEXITCODE -ne 0) {
        throw "cicd runs clear failed with exit code $LASTEXITCODE."
    }
}

$skipPrompt = -not $Prompt.IsPresent

# With no target, 'all' runs every cleanup. Add new ones here and to 'all'.
switch ($Target) {
    'all' {
        Clear-Builds -SkipPrompt $skipPrompt
    }

    'builds' {
        Clear-Builds -SkipPrompt $skipPrompt
    }

    default {
        throw "Unknown target '$Target'. Available targets: all, builds."
    }
}
