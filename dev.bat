@echo off
setlocal
"%~dp0.dev\bin\cicd.exe" %*
exit /b %errorlevel%
