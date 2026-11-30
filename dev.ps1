$env:CICD_WORKSPACE = Join-Path $PSScriptRoot ".dev\workspace"
$env:CICD_CONTROL_REPO = Join-Path $PSScriptRoot ".dev\control"
$executablePath = Join-Path $PSScriptRoot ".dev\bin\cicd.exe"
& $executablePath @args
exit $LASTEXITCODE
