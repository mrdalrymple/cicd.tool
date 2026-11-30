@echo off
setlocal
set "CICD_WORKSPACE=%~dp0.dev\workspace"
set "CICD_CONTROL_REPO=%~dp0.dev\platform"
start "" "%~dp0.dev\bin\cicd.exe" %*
exit /b %errorlevel%
