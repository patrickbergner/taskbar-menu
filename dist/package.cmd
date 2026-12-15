@echo off
rem Builds the release packages from what build.cmd left in the project directory: in this folder, one zip per
rem architecture and SHA256SUMS.txt over them. Run build.cmd first; this script builds none of the executables.
setlocal
pushd "%~dp0.."

go run ./src/package
if errorlevel 1 goto :fail

popd
exit /b 0

:fail
echo.
echo PACKAGING FAILED
popd
exit /b 1
