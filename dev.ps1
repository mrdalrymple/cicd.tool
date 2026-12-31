# Runs the dev build. By default that is local mode: this machine's Docker,
# nothing pushed, and lab\control used as it is, uncommitted changes included.
# With -Kubernetes, stages run in the cluster that .dev\kubernetes\config.yaml
# names, and images are pushed to the registry the control repo names.
param([switch]$Kubernetes)

$dev = Join-Path $PSScriptRoot '.dev'
$names = 'CICD_WORKSPACE', 'CICD_CONTROL_REPO', 'CICD_CONTROL_REPO_URL', 'CICD_LOCAL', 'CICD_EXECUTION_BACKEND'
$before = @{}
foreach ($name in $names) { $before[$name] = [Environment]::GetEnvironmentVariable($name) }
try {
    $env:CICD_CONTROL_REPO_URL = $null
    $env:CICD_LOCAL = $null
    if ($Kubernetes) {
        $mode = '--local=false'
        $env:CICD_WORKSPACE = Join-Path $dev 'kubernetes'
        $env:CICD_CONTROL_REPO = Join-Path $dev 'control'
        $env:CICD_EXECUTION_BACKEND = 'kubernetes'
    }
    else {
        $mode = '--local'
        $env:CICD_WORKSPACE = Join-Path $dev 'local'
        $env:CICD_CONTROL_REPO = Join-Path (Split-Path $PSScriptRoot) 'lab\control'
        $env:CICD_EXECUTION_BACKEND = $null
    }
    & (Join-Path $dev 'bin\cicd.exe') $mode @args
}
finally {
    # They would otherwise stay set in the console this was started from.
    foreach ($name in $names) { [Environment]::SetEnvironmentVariable($name, $before[$name]) }
}
exit $LASTEXITCODE
