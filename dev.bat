@echo off
setlocal
cd /d "%~dp0"
go run ./cmd/cicd --control-repo "%~dp0.dev\platform" "%~dp0.dev\workspace"
exit /b %errorlevel%
