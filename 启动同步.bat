@echo off
cd /d "%~dp0"

if not exist "ohedu-sync.exe" (
  echo 找不到 ohedu-sync.exe，请确认本文件和解压出来的文件在同一个文件夹。
  pause
  exit /b 1
)

start "" "%~dp0ohedu-sync.exe"
