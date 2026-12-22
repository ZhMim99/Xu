@echo off
setlocal EnableExtensions EnableDelayedExpansion

rem ============================================================
rem  Xu Windows 客户端 一键更新 / 安装
rem  用法：直接双击本 bat：
rem    1) 本地 update\ 或程序目录已有安装包 -> 直接使用（离线）
rem    2) 没有安装包 -> 自动从 GitHub 最新 Release 下载并校验
rem       （优先系统代理，其次直连/常见本地代理端口/PowerShell）
rem    也可手动把 zip 放到本目录 update\ 或把 zip 拖到本 bat 上
rem  流程：校验 -> 解压 -> 停客户端 -> 备份 backup\ -> 替换
rem        -> 生成缺失的客户端配置 -> 生成/刷新 FlClash 配置 -> 启动
rem  参数：-y 结束后不暂停
rem ============================================================

set "APP_DIR=%~dp0"
if "%APP_DIR:~-1%"=="\" set "APP_DIR=%APP_DIR:~0,-1%"
set "EXE_NAME=xu.exe"
set "REPO=ZhMim99/Xu"
set "REL_BASE=https://github.com/%REPO%/releases/latest/download"
set "ZIP_NAME=xu-windows-amd64.zip"
set "NO_PAUSE=0"
set "ZIP_ARG="

:parse_args
if "%~1"=="" goto :args_done
if /i "%~1"=="-y" (set "NO_PAUSE=1") else (set "ZIP_ARG=%~1")
shift
goto :parse_args
:args_done

title Xu Windows 客户端一键更新

%SystemRoot%\System32\net.exe session >nul 2>&1
if errorlevel 1 goto :elevate
goto :main

:elevate
echo 需要管理员权限，正在请求提权...
set "ARGS=%*"
set "PSARGS="
if defined ARGS set "PSARGS=-ArgumentList '%ARGS%'"
powershell -NoProfile -Command "Start-Process -FilePath '%~f0' %PSARGS% -Verb RunAs"
exit /b 0

:main
set "FIRST_INSTALL=0"
if exist "%APP_DIR%\%EXE_NAME%" goto :path_ok
echo [提示] 未找到 %EXE_NAME%，按首次安装处理。
set "FIRST_INSTALL=1"

:path_ok
set "DL_DONE=0"
echo [1/6] 查找安装包...
set "ZIP_FILE="
if defined ZIP_ARG if exist "%ZIP_ARG%" for %%F in ("%ZIP_ARG%") do set "ZIP_FILE=%%~fF"
if defined ZIP_FILE goto :zip_found
call :scan_dir "%APP_DIR%\update"
if defined ZIP_FILE goto :zip_found
call :scan_dir "%APP_DIR%"
if defined ZIP_FILE goto :zip_found
echo   本地没有安装包，尝试自动下载最新版...
call :download_latest
if errorlevel 1 goto :err_dl
goto :zip_found

:zip_found
for %%F in ("%ZIP_FILE%") do (
    set "ZIP_FN=%%~nxF"
    set "ZIP_DIR=%%~dpF"
)
echo   安装包：%ZIP_FILE%

set "WORK=%TEMP%\xu-update-%RANDOM%%RANDOM%"
mkdir "%WORK%" >nul 2>&1
if exist "%WORK%" goto :work_ok
echo [错误] 无法创建临时目录：%WORK%
set "RC=1"
goto :finish

:work_ok
echo [2/6] 校验 SHA256...
set "SUM_FILE="
if exist "%ZIP_DIR%SHA256SUMS.txt" set "SUM_FILE=%ZIP_DIR%SHA256SUMS.txt"
if not defined SUM_FILE if exist "%APP_DIR%\SHA256SUMS.txt" set "SUM_FILE=%APP_DIR%\SHA256SUMS.txt"
if not defined SUM_FILE if exist "%APP_DIR%\update\SHA256SUMS.txt" set "SUM_FILE=%APP_DIR%\update\SHA256SUMS.txt"
if defined SUM_FILE goto :verify
echo   [提示] 未找到 SHA256SUMS.txt，跳过校验（建议连同它一起下载）。
goto :extract

:verify
set "EXPECTED="
for /f "usebackq tokens=1" %%A in (`%SystemRoot%\System32\findstr.exe /I /C:"%ZIP_FN%" "%SUM_FILE%"`) do if not defined EXPECTED set "EXPECTED=%%A"
if defined EXPECTED goto :exp_ok
echo   [提示] 校验文件中没有 %ZIP_FN% 的记录，跳过校验。
goto :extract

:exp_ok
set "ACTUAL="
for /f "usebackq delims=" %%H in (`powershell -NoProfile -Command "(Get-FileHash -Algorithm SHA256 -LiteralPath '%ZIP_FILE%').Hash.ToLower()"`) do set "ACTUAL=%%H"
if not defined ACTUAL goto :err_verify
if /i "!EXPECTED!"=="!ACTUAL!" goto :hash_ok
echo [错误] SHA256 不匹配，安装包可能不完整或被改动，已中止（旧版本未动）。
echo   期望: !EXPECTED!
echo   实际: !ACTUAL!
goto :err_verify

:hash_ok
echo   通过：!ACTUAL!

:extract
echo [3/6] 解压安装包...
powershell -NoProfile -Command "$ProgressPreference='SilentlyContinue'; Expand-Archive -LiteralPath '%ZIP_FILE%' -DestinationPath '%WORK%\x' -Force"
if errorlevel 1 goto :err_extract
set "NEW_EXE="
for /r "%WORK%\x" %%F in (xu.exe) do if not defined NEW_EXE if exist "%%~fF" set "NEW_EXE=%%~fF"
rem 兼容 v0.7.0 首包误用的平台文件名；新包统一使用 xu.exe
for /r "%WORK%\x" %%F in (xu-windows-amd64.exe) do if not defined NEW_EXE if exist "%%~fF" set "NEW_EXE=%%~fF"
if defined NEW_EXE goto :extract_ok
echo [错误] 压缩包中未找到 xu.exe 或 xu-windows-amd64.exe，已中止（旧版本未动）。
goto :err_extract

:extract_ok
set "NEW_VER="
for /f "usebackq delims=" %%V in (`"!NEW_EXE!" version 2^>nul`) do if not defined NEW_VER set "NEW_VER=%%V"
if not defined NEW_VER set "NEW_VER=(未知版本)"
echo   新版本：!NEW_VER!
if "%FIRST_INSTALL%"=="1" goto :do_replace
set "OLD_VER="
for /f "usebackq delims=" %%V in (`"%APP_DIR%\%EXE_NAME%" version 2^>nul`) do if not defined OLD_VER set "OLD_VER=%%V"
echo   当前版本：!OLD_VER!
if /i "!OLD_VER!"=="!NEW_VER!" (
    echo   已是最新版本，无需替换。跳到配置检查与启动。
    goto :gen_configs
)

:do_replace
echo [4/6] 停止客户端、备份并替换...
%SystemRoot%\System32\taskkill.exe /IM "%EXE_NAME%" /F >nul 2>&1
for /l %%I in (1,1,10) do (
    %SystemRoot%\System32\tasklist.exe /NH 2>nul | %SystemRoot%\System32\find.exe /I "%EXE_NAME%" >nul
    if errorlevel 1 goto :stopped
    %SystemRoot%\System32\timeout.exe /t 1 /nobreak >nul
)
echo [警告] 客户端进程仍在运行，继续尝试替换...
:stopped
set "BACKUP="
if "%FIRST_INSTALL%"=="1" goto :no_backup
for /f "usebackq delims=" %%T in (`powershell -NoProfile -Command "Get-Date -Format yyyyMMdd-HHmmss"`) do set "STAMP=%%T"
if not exist "%APP_DIR%\backup" mkdir "%APP_DIR%\backup" >nul 2>&1
set "BACKUP=%APP_DIR%\backup\%EXE_NAME%.!STAMP!.bak"
copy /y "%APP_DIR%\%EXE_NAME%" "!BACKUP!" >nul
if errorlevel 1 goto :err_backup
echo   旧版备份：!BACKUP!
:no_backup
set "COPY_OK=0"
for /l %%R in (1,1,6) do (
    if "!COPY_OK!"=="0" (
        copy /y "!NEW_EXE!" "%APP_DIR%\%EXE_NAME%" >nul 2>&1
        if not errorlevel 1 set "COPY_OK=1"
        if "!COPY_OK!"=="0" %SystemRoot%\System32\timeout.exe /t 1 /nobreak >nul
    )
)
if "!COPY_OK!"=="0" echo [错误] 替换 %EXE_NAME% 失败（目标可能被占用或权限不足）。
if "!COPY_OK!"=="0" goto :rollback

:gen_configs
echo [5/6] 检查/生成配置文件...
if not exist "%APP_DIR%\configs" mkdir "%APP_DIR%\configs" >nul 2>&1
rem 从安装包补配置模板（不覆盖已有）
if exist "%WORK%\x\configs\client.example.yaml" if not exist "%APP_DIR%\configs\client.example.yaml" copy /y "%WORK%\x\configs\client.example.yaml" "%APP_DIR%\configs\client.example.yaml" >nul
rem 没有任何 client-*.yaml 时生成待填写的默认配置
set "HAS_CFG=0"
for %%F in ("%APP_DIR%\configs\client-*.yaml") do set "HAS_CFG=1"
if "!HAS_CFG!"=="1" goto :cfg_ok
if exist "%APP_DIR%\configs\client.example.yaml" (
    copy /y "%APP_DIR%\configs\client.example.yaml" "%APP_DIR%\configs\client-default.yaml" >nul
    echo   [提示] 已生成 configs\client-default.yaml，请编辑 server 与 psk 后重跑本脚本。
) else (
    > "%APP_DIR%\configs\client-default.yaml" (
        echo server: "[2001:db8::1]:4433"
        echo psk: "CHANGE_ME"
        echo sni: "xu"
        echo insecure: true
        echo socks5: "127.0.0.1:10808"
        echo auth_window: 30
        echo cc: auto
        echo transport: auto
    )
    echo   [提示] 已生成 configs\client-default.yaml，请编辑 server 与 psk 后重跑本脚本。
)
set "RC=1"
goto :finish_no_start
:cfg_ok
rem 生成/刷新 FlClash 配置：按 client-*.yaml 自动对齐节点端口（PowerShell 处理 YAML 文本）
powershell -NoProfile -ExecutionPolicy Bypass -File "%APP_DIR%\scripts\gen-flclash.ps1" -AppDir "%APP_DIR%"
if errorlevel 1 (
    echo   [警告] FlClash 配置生成失败，不影响客户端启动。
) else (
    echo   FlClash 配置已生成/刷新：configs\flclash-xu.yaml
)

echo [6/6] 启动客户端（后台看门狗，无窗口，崩溃自愈）...
set "START_COUNT=0"
for %%F in ("%APP_DIR%\configs\client-*.yaml") do (
    %SystemRoot%\System32\findstr.exe /I /C:"CHANGE_ME" "%%~fF" >nul 2>&1
    if errorlevel 1 (
        set /a START_COUNT+=1
        echo   纳管：%%~nxF
    ) else (
        echo   [跳过] %%~nxF 含 CHANGE_ME 占位符，请先填写 server/psk
    )
)
rem 注册开机自启计划任务并立即启动看门狗（幂等）
%SystemRoot%\System32\schtasks.exe /Create /TN "XuWatchdog" /TR "wscript.exe //B \"%APP_DIR%\xu-start-hidden.vbs\"" /SC ONLOGON /RL LIMITED /F >nul 2>&1
%SystemRoot%\System32\schtasks.exe /Run /TN "XuWatchdog" >nul 2>&1
rem 某些非交互环境不会立即运行计划任务，直接启动同一隐藏入口兜底
%SystemRoot%\System32\wscript.exe //B "%APP_DIR%\xu-start-hidden.vbs"
if "!START_COUNT!"=="0" (
    echo [错误] 没有可启动的配置（均含占位符）。
    set "RC=1"
    goto :finish_no_start
)
set "STARTED=0"
for /l %%I in (1,1,15) do (
    if "!STARTED!"=="0" (
        %SystemRoot%\System32\tasklist.exe /NH 2>nul | %SystemRoot%\System32\find.exe /I "%EXE_NAME%" >nul
        if not errorlevel 1 set "STARTED=1"
        if "!STARTED!"=="0" %SystemRoot%\System32\timeout.exe /t 1 /nobreak >nul
    )
)
if "!STARTED!"=="0" goto :rollback

echo.
echo [OK] 客户端已更新并启动：!NEW_VER!
%SystemRoot%\System32\tasklist.exe /NH | %SystemRoot%\System32\find.exe /I "%EXE_NAME%"
echo.
echo FlClash 导入 configs\flclash-xu.yaml 即可使用（配置页 + - 文件）。
set "RC=0"
del /f /q "%ZIP_FILE%" >nul 2>&1
if exist "%ZIP_DIR%SHA256SUMS.txt" del /f /q "%ZIP_DIR%SHA256SUMS.txt" >nul 2>&1
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
goto :finish

rem ============================================================
rem  自动下载：先取 SHA256SUMS.txt，再取 xu-windows-amd64.zip
rem ============================================================
:download_latest
set "DL_DIR=%APP_DIR%\update"
if not exist "%DL_DIR%" mkdir "%DL_DIR%" >nul 2>&1
echo   获取 SHA256SUMS.txt...
call :fetch "%REL_BASE%/SHA256SUMS.txt" "%DL_DIR%\SHA256SUMS.txt"
if errorlevel 1 (
    echo   [错误] 无法下载 SHA256SUMS.txt（系统代理、直连、常见本地代理均失败）。
    exit /b 1
)
echo   正在下载 %ZIP_NAME%，请稍候...
call :fetch "%REL_BASE%/%ZIP_NAME%" "%DL_DIR%\%ZIP_NAME%"
if errorlevel 1 (
    echo   [错误] 下载 %ZIP_NAME% 失败（网络/代理不可用）。
    exit /b 1
)
set "ZIP_FILE=%DL_DIR%\%ZIP_NAME%"
set "DL_DONE=1"
echo   已下载：!ZIP_FILE!
exit /b 0

rem 依次尝试多个下载通道，成功返回 0，全部失败返回 1
:fetch
set "FETCH_URL=%~1"
set "FETCH_OUT=%~2"
set "SYSPROXY="
for /f "usebackq delims=" %%P in (`powershell -NoProfile -Command "$p=Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -ErrorAction SilentlyContinue; if($p.ProxyEnable -eq 1 -and $p.ProxyServer){ $v=($p.ProxyServer -split ';')[0]; if($v -match '='){$v=($v -split '=')[1]}; if($v -notmatch '://'){$v='http://'+$v}; $v }" 2^>nul`) do if not defined SYSPROXY set "SYSPROXY=%%P"
del /f /q "!FETCH_OUT!" >nul 2>&1
where curl.exe >nul 2>&1
if errorlevel 1 goto :fetch_ps
if defined SYSPROXY (
    call :curl_try proxy "!SYSPROXY!"
    if not errorlevel 1 exit /b 0
)
call :curl_try direct
if not errorlevel 1 exit /b 0
for %%P in (http://127.0.0.1:7890 http://127.0.0.1:7891 http://127.0.0.1:7897 http://127.0.0.1:10809) do (
    if /i not "%%P"=="!SYSPROXY!" (
        call :curl_try proxy "%%P"
        if not errorlevel 1 exit /b 0
    )
)
:fetch_ps
call :ps_try
if not errorlevel 1 exit /b 0
exit /b 1

:curl_try
if /i "%~1"=="proxy" (
    curl.exe -fsSL --proxy "%~2" --connect-timeout 6 --max-time 300 --retry 1 -o "!FETCH_OUT!" "!FETCH_URL!" >nul 2>&1
) else (
    curl.exe -fsSL --noproxy "*" --connect-timeout 6 --max-time 300 --retry 1 -o "!FETCH_OUT!" "!FETCH_URL!" >nul 2>&1
)
if not errorlevel 1 if exist "!FETCH_OUT!" exit /b 0
del /f /q "!FETCH_OUT!" >nul 2>&1
exit /b 1

:ps_try
powershell -NoProfile -Command "try { [Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12; Invoke-WebRequest -UseBasicParsing -Uri '!FETCH_URL!' -OutFile '!FETCH_OUT!' -TimeoutSec 300 -ErrorAction Stop } catch { exit 1 }" >nul 2>&1
if not errorlevel 1 if exist "!FETCH_OUT!" exit /b 0
del /f /q "!FETCH_OUT!" >nul 2>&1
exit /b 1

:rollback
echo.
if "%FIRST_INSTALL%"=="1" goto :rollback_failed
if not defined BACKUP goto :rollback_failed
echo [错误] 客户端启动失败，正在回滚旧版本...
%SystemRoot%\System32\taskkill.exe /IM "%EXE_NAME%" /F >nul 2>&1
copy /y "!BACKUP!" "%APP_DIR%\%EXE_NAME%" >nul
for %%F in ("%APP_DIR%\configs\client-*.yaml") do (
    %SystemRoot%\System32\findstr.exe /I /C:"CHANGE_ME" "%%~fF" >nul 2>&1
    if errorlevel 1 start "xu-rb-%%~nF" /min "%APP_DIR%\%EXE_NAME%" client -c "%%~fF"
)
set "RB_OK=0"
for /l %%I in (1,1,15) do (
    if "!RB_OK!"=="0" (
        %SystemRoot%\System32\tasklist.exe /NH 2>nul | %SystemRoot%\System32\find.exe /I "%EXE_NAME%" >nul
        if not errorlevel 1 set "RB_OK=1"
        if "!RB_OK!"=="0" %SystemRoot%\System32\timeout.exe /t 1 /nobreak >nul
    )
)
if "!RB_OK!"=="0" goto :rollback_failed
echo [警告] 已回滚到旧版本并重新启动。
set "RC=1"
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
goto :finish

:rollback_failed
echo [错误] 启动失败且无法回滚，请检查 configs\client-*.yaml 配置与网络。
set "RC=1"
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
goto :finish

:err_dl
echo [错误] 自动下载失败，旧版本未改动。
echo   请检查网络/代理后重试，或手动下载后放到：
echo     %APP_DIR%\update\%ZIP_NAME%
echo   下载页：https://github.com/%REPO%/releases/latest
set "RC=1"
goto :finish

:err_verify
echo [错误] 校验失败，已中止，旧版本未改动。
if "!DL_DONE!"=="1" del /f /q "!ZIP_FILE!" >nul 2>&1
set "RC=1"
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
goto :finish

:err_extract
echo [错误] 解压失败，已中止，旧版本未改动。
set "RC=1"
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
goto :finish

:err_backup
echo [错误] 备份旧版本失败，已中止，未做任何替换。
set "RC=1"
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
goto :finish

:scan_dir
if "%~1"=="" exit /b
if not exist "%~1" exit /b
for /f "delims=" %%F in ('dir /b /a-d "%~1\xu-windows-amd64*.zip" 2^>nul') do (
    if not defined ZIP_FILE set "ZIP_FILE=%~1\%%F"
)
exit /b

:finish_no_start
if exist "!WORK!" rmdir /s /q "!WORK!" >nul 2>&1
:finish
if not "%NO_PAUSE%"=="1" pause
exit /b %RC%