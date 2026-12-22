@echo off
setlocal EnableExtensions EnableDelayedExpansion

rem ============================================================
rem  Xu 一键添加节点
rem  用法：双击本 bat，按提示粘贴服务器安装输出的信息即可：
rem    1) 节点名（如 hk / jp / la，随意起）
rem    2) server 地址（安装输出的 客户端 server 填: 后面那串）
rem    3) PSK（安装输出的 PSK: 后面那串）
rem  自动完成：生成 configs\client-<名>.yaml -> 启动隧道
rem            -> 刷新 FlClash 配置（新节点自动进策略组）
rem  也支持命令行: xu-add.bat <名> <server> <psk> [本地端口]
rem ============================================================

set "APP_DIR=%~dp0"
if "%APP_DIR:~-1%"=="\" set "APP_DIR=%APP_DIR:~0,-1%"
set "EXE_NAME=xu.exe"
title Xu 一键添加节点

if not exist "%APP_DIR%\%EXE_NAME%" (
    echo [错误] 未找到 %EXE_NAME%，请先运行 xu-update.bat 安装客户端。
    goto :fail
)

rem ---------- 参数或交互 ----------
set "NAME=%~1"
set "SERVER=%~2"
set "PSK=%~3"
set "PORT=%~4"
set "NO_PAUSE=0"
if /i "%~5"=="-y" set "NO_PAUSE=1"

if not defined NAME (
    echo ==== Xu 一键添加节点 ====
    echo 提示: 信息来自服务器一键脚本安装完成后的输出。
    echo.
    set /p NAME=节点名（如 hk / jp / la）: 
)
if not defined NAME ( echo [错误] 节点名不能为空。& goto :fail )
rem 节点名仅允许字母数字连字符
echo %NAME%| %SystemRoot%\System32\findstr.exe /R "^[a-zA-Z0-9-][a-zA-Z0-9-]*$" >nul
if errorlevel 1 ( echo [错误] 节点名只能用字母/数字/连字符。& goto :fail )

if exist "%APP_DIR%\configs\client-%NAME%.yaml" (
    set /p OVERWRITE=节点 %NAME% 已存在，覆盖？[y/N]: 
    if /i not "!OVERWRITE!"=="y" ( echo 已取消。& goto :end )
)

if not defined SERVER set /p SERVER=server 地址（如 [2602:xxxx::2]:4433 或 1.2.3.4:4433）: 
if not defined SERVER ( echo [错误] server 不能为空。& goto :fail )
if not defined PSK set /p PSK=PSK 密钥: 
if not defined PSK ( echo [错误] PSK 不能为空。& goto :fail )

rem ---------- 自动分配本地端口（10808 起递增，避开已用） ----------
if not defined PORT (
    set /a PORT=10808
    :port_loop
    for %%F in ("%APP_DIR%\configs\client-*.yaml") do (
        %SystemRoot%\System32\findstr.exe /C:":!PORT!" "%%~fF" >nul 2>&1
        if not errorlevel 1 (
            set /a PORT+=1
            goto :port_loop
        )
    )
)
echo.
echo   节点名: %NAME%   本地 SOCKS5 端口: %PORT%

rem ---------- 生成客户端配置 ----------
if not exist "%APP_DIR%\configs" mkdir "%APP_DIR%\configs" >nul 2>&1
> "%APP_DIR%\configs\client-%NAME%.yaml" (
    echo server: "%SERVER%"
    echo psk: "%PSK%"
    echo sni: "xu"
    echo insecure: true
    echo socks5: "127.0.0.1:%PORT%"
    echo auth_window: 30
    echo cc: auto
    echo transport: auto
)
echo [1/3] 已生成 configs\client-%NAME%.yaml

rem ---------- 启动隧道（后台看门狗纳管，无窗口，崩溃自愈） ----------
echo [2/3] 启动隧道...
schtasks /Create /TN "XuWatchdog" /TR "wscript.exe //B \"%APP_DIR%\xu-start-hidden.vbs\"" /SC ONLOGON /RL LIMITED /F >nul 2>&1
schtasks /Run /TN "XuWatchdog" >nul 2>&1
rem 等待并验证端口
set "UP=0"
for /l %%I in (1,1,10) do (
    if "!UP!"=="0" (
        %SystemRoot%\System32\ping.exe -n 2 127.0.0.1 >nul
        %SystemRoot%\System32\netstat.exe -ano | %SystemRoot%\System32\findstr.exe /C:"127.0.0.1:%PORT%" | %SystemRoot%\System32\findstr.exe /C:"LISTENING" >nul
        if not errorlevel 1 set "UP=1"
    )
)
if "!UP!"=="0" (
    echo [警告] 端口 %PORT% 未监听，请检查 server 地址/PSK 是否正确、服务器防火墙是否放行 UDP。
    echo        查看日志 logs\client-%NAME%.log 的报错信息。
)

rem ---------- 刷新 FlClash 配置 ----------
echo [3/3] 刷新 FlClash 配置...
if exist "%APP_DIR%\scripts\gen-flclash.ps1" (
    powershell -NoProfile -ExecutionPolicy Bypass -File "%APP_DIR%\scripts\gen-flclash.ps1" -AppDir "%APP_DIR%"
    if errorlevel 1 (
        echo   [警告] FlClash 配置刷新失败，可手动添加 SOCKS5 节点 127.0.0.1:%PORT%
    ) else (
        echo   已更新 configs\flclash-xu.yaml（新节点 xu-%NAME% 已加入策略组）
    )
) else (
    echo   [提示] 未找到生成脚本，请在 FlClash 手动添加 SOCKS5 节点 127.0.0.1:%PORT%
)

echo.
echo ==== 完成 ====
echo 隧道: 127.0.0.1:%PORT%（后台运行无窗口，崩溃 30 秒内自愈，开机自启）
echo FlClash: 配置页重新导入 configs\flclash-xu.yaml，代理组选 xu-%NAME%
echo 验证: curl -x socks5h://127.0.0.1:%PORT% https://api64.ipify.org 应返回服务器 IP
goto :end

:fail
echo.
pause
exit /b 1
:end
echo.
pause
exit /b 0