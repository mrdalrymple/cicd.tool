@echo off
setlocal
cd /d "%~dp0"
go build -o "%~dp0cicd.exe" ./cmd/cicd
exit /b %errorlevel%
