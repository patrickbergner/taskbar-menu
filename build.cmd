@echo off
setlocal
set ROOT=%~dp0

pushd "%ROOT%"

set /p VERSION=<"%ROOT%VERSION"

rem Go's license asks for its text where the exe is distributed.
echo [1/5] Write LICENSES-third-party.txt
go run ./src/licenses LICENSES-third-party.txt
if errorlevel 1 goto :fail

rem The Go toolchain has no resource compiler, so the icon is stamped into the finished PE
rem using this little helper tool. It writes the target's resource directory as file data
rem rather than loading it, so one host-arch build of SetIcon can stamp exes of either
rem target architecture below.
echo [2/5] Build SetIcon
set GOOS=windows
go build -trimpath -ldflags="-s -w" -o "%ROOT%SetIcon.exe" ./src/seticon
if errorlevel 1 goto :fail

echo [3/5] Build TaskbarMenu (AMD64)
set GOARCH=amd64
go build -trimpath -ldflags="-s -w -H windowsgui -X main.version=%VERSION%" -o "%ROOT%TaskbarMenu-amd64.exe" ./src
if errorlevel 1 goto :fail

echo [4/5] Build TaskbarMenu (ARM64)
set GOARCH=arm64
go build -trimpath -ldflags="-s -w -H windowsgui -X main.version=%VERSION%" -o "%ROOT%TaskbarMenu-arm64.exe" ./src
if errorlevel 1 goto :fail
set GOARCH=

echo [5/5] Set Application Icon and Version (%VERSION%)
"%ROOT%SetIcon.exe" "%ROOT%TaskbarMenu-amd64.exe" "%ROOT%app-icon\icon.ico" "%VERSION%"
if errorlevel 1 goto :fail
"%ROOT%SetIcon.exe" "%ROOT%TaskbarMenu-arm64.exe" "%ROOT%app-icon\icon.ico" "%VERSION%"
if errorlevel 1 goto :fail

echo.
echo Done: %ROOT%TaskbarMenu-amd64.exe, %ROOT%TaskbarMenu-arm64.exe
popd
goto :eof

:fail
echo.
echo BUILD FAILED
popd
exit /b 1
