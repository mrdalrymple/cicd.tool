$batchPath = Join-Path $PSScriptRoot "dev.bat"
& $batchPath @args
exit $LASTEXITCODE
