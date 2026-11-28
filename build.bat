@echo off
setlocal
cd /d "%~dp0"
if not exist "%~dp0.dev\bin" mkdir "%~dp0.dev\bin"
if errorlevel 1 exit /b %errorlevel%
go build -o "%~dp0.dev\bin\cicd.exe" ./cmd/cicd
exit /b %errorlevel%
