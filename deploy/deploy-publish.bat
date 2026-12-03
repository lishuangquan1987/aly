@echo off
rem ===========================================================================
rem  KEEP THIS FILE PURE ASCII AND CRLF. Never paste non-ASCII text here.
rem
rem  cmd.exe decodes batch bytes with the OEM codepage (936/GBK on Chinese
rem  Windows). UTF-8 Chinese makes cmd lose its line offset: it executes
rem  fragments of the comment lines as commands and splits "set" lines in half.
rem  Chinese rationale: AGENTS.md section 6.2 / client/aly-client/BUILD.md.
rem ===========================================================================
rem  deploy-publish.go prints Chinese progress lines; the default console
rem  codepage (936) renders them as mojibake, so switch to 65001 first.
chcp 65001 >nul

rem  Clear inherited cross-compile vars: with GOOS/GOARCH exported (e.g.
rem  linux/arm64) go run produces an unusable binary and the orchestrator
rem  fails at startup. Same guard as deploy-client.bat.
set GOOS=
set GOARCH=
rem  Clear GOROOT: the go.exe on PATH derives its own root from its executable
rem  path; a stale GOROOT from the 1.10.8 toolchain breaks it. Never hardcode
rem  a machine path here - it breaks on every other machine.
set GOROOT=
rem  The orchestrator itself is a go.mod-free standalone script run via go run;
rem  GOPATH only needs to hold the module cache it reads for the mounts.
if not defined GOPATH set GOPATH=%USERPROFILE%\go

cd /d "%~dp0"
go run "%~dp0deploy-publish.go" %*

rem  Capture the exit code before pause: pause resets errorlevel to 0, and the
rem  batch must exit with the build/copy result.
set RC=%ERRORLEVEL%
pause
exit /b %RC%
