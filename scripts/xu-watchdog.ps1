# xu-watchdog.ps1 — Xu 隧道看门狗：无窗口后台运行全部 client-*.yaml 隧道
# 每 30s 巡检：配置里有而进程没跑的隧道自动拉起（崩溃自愈）。
# 由计划任务 XuWatchdog 在登录时启动；手动启动: wscript xu-start-hidden.vbs
$ErrorActionPreference = 'SilentlyContinue'
$AppDir = Split-Path -Parent $PSScriptRoot
if (-not (Test-Path (Join-Path $AppDir 'xu.exe'))) { $AppDir = $PSScriptRoot }
$exe = Join-Path $AppDir 'xu.exe'
$logDir = Join-Path $AppDir 'logs'
New-Item -ItemType Directory -Path $logDir -Force | Out-Null

# 单实例互斥
$mutex = New-Object System.Threading.Mutex($false, 'Global\XuWatchdog')
if (-not $mutex.WaitOne(0)) { exit 0 }

function Get-RunningConfigs {
    # 返回正在运行的 xu client 的配置文件名集合（按命令行匹配）
    $set = @{}
    Get-CimInstance Win32_Process -Filter "Name='xu.exe'" | ForEach-Object {
        if ($_.CommandLine -match 'client-(\w[\w-]*)\.yaml') { $set[$Matches[1]] = $true }
    }
    return $set
}

while ($true) {
    $running = Get-RunningConfigs
    Get-ChildItem -Path (Join-Path $AppDir 'configs') -Filter 'client-*.yaml' | ForEach-Object {
        $name = $_.BaseName -replace '^client-', ''
        if ($name -eq 'default') { return }
        $content = Get-Content -LiteralPath $_.FullName -Raw
        if ($content -match 'CHANGE_ME') { return }
        if (-not $running.ContainsKey($name)) {
            $log = Join-Path $logDir "client-$name.log"
            # 单字符串参数（路径无空格）：数组传参会被 PS 加外层引号导致 cmd 解析失败
            $cmdLine = "/c $exe client -c $($_.FullName) >> $log 2>&1"
            Start-Process -FilePath "$env:SystemRoot\System32\cmd.exe" -ArgumentList $cmdLine -WindowStyle Hidden
        }
    }
    Start-Sleep -Seconds 30
}