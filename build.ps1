$ErrorActionPreference = "Stop"
Push-Location $PSScriptRoot
try {
    & go build -o (Join-Path $PSScriptRoot "cicd.exe") ./cmd/cicd
    if ($LASTEXITCODE -ne 0) {
        exit $LASTEXITCODE
    }
}
finally {
    Pop-Location
}
