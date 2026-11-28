$ErrorActionPreference = "Stop"
Push-Location $PSScriptRoot
try {
    $outputDirectory = Join-Path $PSScriptRoot ".dev\bin"
    New-Item -ItemType Directory -Path $outputDirectory -Force | Out-Null
    & go build -o (Join-Path $outputDirectory "cicd.exe") ./cmd/cicd
    if ($LASTEXITCODE -ne 0) {
        exit $LASTEXITCODE
    }
}
finally {
    Pop-Location
}
