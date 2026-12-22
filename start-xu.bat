@echo off
rem xu launcher: start AWS (SOCKS5 10809) and SGLite6 (SOCKS5 10808) tunnels.
rem Each tunnel runs in its own minimized window and keeps running after
rem this launcher exits. Close a tunnel window to stop that tunnel.
rem If a port is already in use, that tunnel window will show an error:
rem it means the tunnel is already running, just close the error window.
cd /d "%~dp0"
start "xu-aws" /min "%~dp0xu.exe" client -c "%~dp0configs\client-aws.yaml"
start "xu-sglite" /min "%~dp0xu.exe" client -c "%~dp0configs\client-sglite.yaml"
echo Started xu-aws (10809) and xu-sglite (10808).
ping -n 4 127.0.0.1 >nul