@echo off
setlocal
set "DIR=%~dp0"
if not exist "%DIR%qemu-manager.exe" (
  echo 找不到可执行文件：%DIR%qemu-manager.exe 1>&2
  exit /b 1
)
if exist "%DIR%config.json" (
  "%DIR%qemu-manager.exe" serve --config "%DIR%config.json" %*
) else (
  "%DIR%qemu-manager.exe" serve %*
)
endlocal
