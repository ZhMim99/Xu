# gen-flclash.ps1 — 由 xu-update.bat 调用：按 configs\client-*.yaml 生成/刷新 FlClash 配置
# 逻辑：读模板 configs\flclash-xu.example.yaml；扫描 client-*.yaml 的 socks5 端口，
#       将模板中 xu 节点的端口对齐到实际配置；输出 configs\flclash-xu.yaml。
# 模板缺失时从 GitHub 下载。不改动用户已有的其他节点/规则。
param([Parameter(Mandatory=$true)][string]$AppDir)

$ErrorActionPreference = 'Stop'
$cfgDir  = Join-Path $AppDir 'configs'
$tplPath = Join-Path $cfgDir 'flclash-xu.example.yaml'
$outPath = Join-Path $cfgDir 'flclash-xu.yaml'

# 1) 模板保障
if (-not (Test-Path $tplPath)) {
    $url = 'https://raw.githubusercontent.com/ZhMim99/Xu/main/configs/flclash-xu.example.yaml'
    $ok = $false
    foreach ($proxy in @($null, 'http://127.0.0.1:7890', 'http://127.0.0.1:7897')) {
        try {
            if ($proxy) { Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $tplPath -Proxy $proxy -TimeoutSec 30 }
            else        { Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $tplPath -TimeoutSec 30 }
            $ok = $true; break
        } catch { }
    }
    if (-not $ok) { Write-Host '  [警告] 模板下载失败，跳过 FlClash 配置生成'; exit 1 }
}
$text = Get-Content -LiteralPath $tplPath -Raw -Encoding UTF8

# 2) 扫描客户端配置：文件名 -> socks5 端口（简单行解析，无需 YAML 库）
$map = @{}   # node name -> local port
Get-ChildItem -Path $cfgDir -Filter 'client-*.yaml' | ForEach-Object {
    $name = $_.BaseName -replace '^client-', ''
    if ($name -eq 'default') { return }
    $port = $null
    foreach ($line in (Get-Content -LiteralPath $_.FullName -Encoding UTF8)) {
        if ($line -match '^\s*socks5:\s*"?127\.0\.0\.1:(\d+)"?') { $port = [int]$Matches[1]; break }
    }
    if ($null -eq $port) { return }
    if ($name -eq 'aws') { $map['xu-quic-aws'] = $port }
    elseif ($name -eq 'sglite') { $map['xu-quic'] = $port }
    else { $map["xu-$name"] = $port }
}
if ($map.Count -eq 0) { Write-Host '  [警告] 未找到有效 client-*.yaml，按模板默认端口生成' }

# 3) 对齐端口：仅处理 xu 节点定义块（name/type/server/port/udp 五行结构或流式）
foreach ($node in @('xu-quic-aws','xu-quic')) {
    if (-not $map.ContainsKey($node)) { continue }
    $p = $map[$node]
    # 块式:  - name: xu-quic-aws ... port: 10809（同块内）
    $pattern = "(?s)(- name: $([regex]::Escape($node))\r?\n(?:.*?\r?\n)*?\s*port: )\d+"
    $text = [regex]::Replace($text, $pattern, "`${1}$p")
    # 流式: {name: xu-quic-aws, ... port: 10809, ...}
    $pattern2 = "(\{name: $([regex]::Escape($node)),[^}]*?port: )\d+"
    $text = [regex]::Replace($text, $pattern2, "`${1}$p")
}

# 4) 新增节点（client-xxx.yaml 中模板没有的节点）：插入 proxies 列表头部
$newNodes = $map.GetEnumerator() | Where-Object { $_.Key -notin @('xu-quic-aws','xu-quic') }
foreach ($e in $newNodes) {
    if ($text -match [regex]::Escape("name: $($e.Key)")) { continue }
    $block = "- name: $($e.Key)`n  type: socks5`n  server: 127.0.0.1`n  port: $($e.Value)`n  udp: false`n"
    $text = $text -replace '(?m)^proxies:\s*\r?\n', "proxies:`n$block"
    # 注入到“节点选择”组末尾（缩进跟随该组现有成员行；组结束=下一列表项/下一键）
    $grpMatch = [regex]::Match($text, "(?s)- name: 节点选择\r?\n.*?\s*proxies:\r?\n([ \t]*)- ")
    if ($grpMatch.Success) {
        $indent = $grpMatch.Groups[1].Value
        # 匹配整个节点选择组的 proxies 成员块（连续同缩进 "- " 行）
        $pattern = "(?s)(- name: 节点选择\r?\n(?:.*?\r?\n)*?\s*proxies:\r?\n(?:$indent- [^\r\n]*\r?\n)+)"
        $m = [regex]::Match($text, $pattern)
        if ($m.Success -and $m.Value -notmatch [regex]::Escape("- $($e.Key)")) {
            $text = $text.Substring(0, $m.Index) + $m.Value + "$indent- $($e.Key)`n" + $text.Substring($m.Index + $m.Length)
        }
    }
}

# 5) 写出（UTF8 无 BOM）
[System.IO.File]::WriteAllText($outPath, $text, (New-Object System.Text.UTF8Encoding($false)))
Write-Host "  节点端口映射: $(($map.GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ', ')"
exit 0