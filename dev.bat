@echo off
rem As dev.ps1, in a separate console window.
setlocal
set "CICD_CONTROL_REPO_URL="
set "CICD_LOCAL="
set "CICD_EXECUTION_BACKEND="
set "arguments=%*"
if /i "%~1"=="-Kubernetes" goto kubernetes
set "CICD_WORKSPACE=%~dp0.dev\local"
set "CICD_CONTROL_REPO=%~dp0..\lab\control"
start "" "%~dp0.dev\bin\cicd.exe" --local %arguments%
exit /b %errorlevel%

:kubernetes
for /f "tokens=1,*" %%a in ("%*") do set "arguments=%%b"
set "CICD_WORKSPACE=%~dp0.dev\kubernetes"
set "CICD_CONTROL_REPO=%~dp0.dev\control"
set "CICD_EXECUTION_BACKEND=kubernetes"
start "" "%~dp0.dev\bin\cicd.exe" --local=false %arguments%
exit /b %errorlevel%
