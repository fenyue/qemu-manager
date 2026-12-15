@echo off
setlocal
set "DIR=%~dp0"
if not exist "%DIR%qemu-manager.exe" (
  echo 找不到可执行文件：%DIR%qemu-manager.exe 1>&2
  exit /b 1
)
rem macOS 的本地网络放行在 Windows 上是空操作；保留调用以便同一套启动脚本。
"%DIR%qemu-manager.exe" setup-local-network --auto --quiet
if exist "%DIR%config.json" (
  "%DIR%qemu-manager.exe" serve --config "%DIR%config.json" %*
) else (
  "%DIR%qemu-manager.exe" serve %*
)
endlocal
