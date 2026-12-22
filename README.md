# Xu

**QUIC-based encrypted tunnel proxy with adaptive congestion control.**
为高延迟、高丢包、丢包随时段变化的线路设计的加密隧道代理。单二进制，客户端 + 服务端。

```
本地应用 / Clash 类客户端
   │ SOCKS5 (127.0.0.1:10808)
   ▼
xu client
   │ 单条 QUIC 连接 · TLS 1.3 · 每请求一条流（原生无队头阻塞）
   │ PSK 1-RTT 认证 (HMAC + 时间窗 + nonce 防重放)
   ▼
xu server (UDP 4433, IPv4/IPv6 双栈)
   │ TCP 拨号目标
   ▼
目标网站
```

## 特性

- **零特权部署**：普通 UDP socket，无 root 抓包、无 Npcap/驱动、不改防火墙规则
  （对比 FakeTCP 类方案），全新服务器一条命令装完
- **真 TLS 1.3**（crypto/tls 标准实现）+ ALPN，PSK 认证防重放
- **QUIC 多流复用**：每条 TCP 请求独立流，原生消除队头阻塞，断线惰性重连
- **自适应拥塞控制 `cc: auto`（核心）**：BBR 带宽/RTT 模型自动探测线路容量
  （随时段自动升降）+ 有界丢包补偿（近 5s ACK 率统计，窗口最多放大 2.5x，
  pacing 仍由 BBR 控制防重传风暴）。早上线路好自动跑快，晚高峰丢包重自动补偿，
  无需人工声明带宽
- 可选 `bbr` / `brutal`（Hysteria 同款定速，需声明带宽）/ `cubic`
- **自动传输协商 `transport: auto`（v0.7 默认）**：ALPN 双端能力协商，同 UDP 端口
  同时接受 QUIC/UDPFEC；v0.7.2 起用带序号的 QUIC DATAGRAM 独立测量上下行丢包，
  不再依赖会受纯 ACK 包稀释的 QUIC `PacketsLost`。新通道完成 TLS+PSK 认证并通过
  旧通道确认后才切换；旧服务端保持 QUIC。
- 大流控窗口（32MB/64MB）适配高 BDP 长肥管道
- IPv4/IPv6 双栈，SOCKS5 入口，systemd 常驻，FlClash/Clash 系一键接入

## 实测（真实跨境 IPv6 线路，RTT ~335ms，回程随机丢包）

同一台服务器同一线路，三代拥塞控制演进：

| 算法 | 单流 | 6 并发合计 | 服务器 CPU 峰值 |
|---|---|---|---|
| Cubic (quic-go 默认) | 25 KB/s | ~26 KB/s | — |
| BBR | 656 KB/s | — | — |
| Brutal@100Mbps | 3.5-5.4 MB/s | ~6 MB/s（含重传空转） | 87% |
| Brutal@40Mbps | 1.0-1.7 MB/s | 3.9 MB/s | 33% |
| **auto（默认）** | **1.75-1.80 MB/s 波动<3%** | **11.8 MB/s** | **13%** |

干净线路（低 RTT 低丢包 VPS）：单流 12-24 MB/s，50MB 持续 26.9 MB/s。
多路 1080p 直播（每路 ~1MB/s）在烂线路上稳定流畅。
以上为本项目作者线路实测，非实验室基准，你的结果取决于线路。

## 快速开始

**免编译**：从 [Releases](https://github.com/ZhMim99/Xu/releases/latest) 下载对应平台压缩包
（Windows / Linux amd64/arm64 / macOS，附 SHA256SUMS）。

### 服务端（全新 Debian/Ubuntu/CentOS 服务器）

**方式 A（推荐）：SSH 登录服务器后一条命令，零交互全自动**：

```bash
bash <(wget -qO- https://raw.githubusercontent.com/ZhMim99/Xu/main/install.sh)
# 或
bash <(curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu/main/install.sh)
```

自动完成：检测架构 → 查询最新版本 → 下载（直连失败自动切加速镜像）→ SHA256 校验 →
安装 → 随机 PSK → systemd 常驻自启 → 放行本机防火墙 → 打印 PSK 与客户端配置。
**默认 `cc: auto` + `transport: auto`**，新服务器无需预先判断该开 QUIC 还是 FEC。

可选环境变量：`XU_PORT=4433 XU_CC=auto XU_TRANSPORT=auto XU_VER=v0.7.2 XU_MIRROR=1`，例如：

```bash
XU_PORT=8443 bash <(wget -qO- https://raw.githubusercontent.com/ZhMim99/Xu/main/install.sh)
```

管理：`... install.sh version` **查看已装版本并对比最新版**（提示是否需升级）；
`... install.sh status` 查看状态；`... install.sh uninstall` 卸载。

**升级**：重跑同一条 install 命令即自动升级到最新 Release——
自动保留现有 PSK / 端口 / 拥塞控制配置，**客户端无需任何改动**；
已是最新则提示后跳过（强制重装用 `XU_FORCE=1`）。

方式 B：从 Releases 下载 linux 包拷到服务器解压后：

```bash
sudo ./deploy-server.sh                # 默认 auto 自适应 + 随机 PSK
sudo ./deploy-server.sh --port 4433 --cc auto
```

脚本自动：安装二进制 → 生成随机 PSK → 写 `/etc/xu/server.yaml`(600) →
systemd 常驻自启 → 放行本机防火墙 UDP 端口 → 打印 PSK 与客户端地址。
**云服务器（AWS/GCP 等）还需在控制台安全组放行 UDP 端口。**

### 客户端（Windows / Linux / macOS）

**后台常驻与自愈**：隧道由看门狗（计划任务 `XuWatchdog`）无窗口后台运行，
每 30s 巡检，进程崩溃/被误杀自动拉起，登录 Windows 自动启动——没有窗口可误关。
日志在 `logs\client-*.log`。手动启动看门狗：双击 `xu-start-hidden.vbs`。
停止全部隧道：任务计划程序停用 XuWatchdog 并结束 xu.exe 进程。

**Windows 添加新服务器节点**：双击 `xu-add.bat`，按提示粘贴服务器安装输出的
三项信息（节点名 / server 地址 / PSK）——自动生成客户端配置、分配本地端口、
启动隧道、把新节点加进 FlClash 配置的策略组。以后每加一台服务器就是双击一次。

**Windows 一键更新/安装**：双击 `xu-update.bat`（或把 Release 的 zip 拖到它上面）——
自动下载最新 Release → SHA256 校验 → 停旧进程 → 备份 → 替换 → 生成缺失配置 →
按 `configs\client-*.yaml` 自动生成/刷新 FlClash 配置 → 启动全部隧道；
已是最新自动跳过替换，启动失败自动回滚旧版。首次使用需在生成的
`configs\client-default.yaml` 里填 server/psk。

手动方式：

```bash
cp configs/client.example.yaml configs/client.yaml
# 编辑: server 填服务器地址, psk 填部署输出的密钥
./xu client -c configs/client.yaml     # Windows: xu.exe
```

验证：`curl -x socks5h://127.0.0.1:10808 https://api64.ipify.org`
应返回服务器 IP。

### Clash 系客户端（FlClash / Mihomo / Clash Verge）

添加 SOCKS5 节点 `127.0.0.1:10808`（命名 xu），或用
`configs/flclash-override.js` 脚本覆写自动追加节点。
注意：当前版本仅转发 TCP，节点请关闭 UDP。

## 拥塞控制选择

| cc | 适用 | 说明 |
|---|---|---|
| `auto`（默认） | 所有线路，尤其丢包随时段变化 | BBR 自动探测 + 有界丢包补偿，免调参 |
| `bbr` | 干净低丢包线路 | 标准 BBR，公平性好 |
| `brutal` | 已知固定容量的烂线路 | 需 `up_mbps`/`down_mbps` 声明带宽，过高会重传风暴 |
| `cubic` | 保守回退 | 高丢包下吞吐差 |

## 构建

```bash
go build -trimpath -ldflags="-s -w" -o xu ./cmd/xu           # 本机
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/xu-linux-amd64 ./cmd/xu
GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/xu-linux-arm64 ./cmd/xu
go test ./... -count=1                                        # 单元 + 回环 E2E
```

依赖 Go ≥1.26；QUIC 基于 sagernet/quic-go 分支（支持自定义拥塞控制），
BBR/Brutal 算法来自 sagernet/sing-quic（Hysteria/TUIC 同源）。
国内网络建议 `go env -w GOPROXY=https://goproxy.cn,direct`。

## 目录

```
cmd/xu/              入口 (client / server / gen-cert / version)
internal/proto/      流内请求/响应线格式
internal/auth/       PSK HMAC 1-RTT 认证 + 防重放
internal/transport/  QUIC 封装 + auto 自适应拥塞控制 (auto_cc.go)
internal/socks5/     SOCKS5 入口 (RFC 1928 CONNECT)
internal/client/     会话管理 / 惰性重连
internal/server/     监听 / 认证 / 拨号
internal/config/     YAML 配置 (XU_PSK 环境变量覆盖)
configs/             配置模板 + Clash 覆写脚本
scripts/             一键部署 / 远程安装
```

## 自动 QUIC / FEC（v0.7，`transport: auto`）

服务端在同一 UDP 端口运行两个独立 QUIC Transport：普通 QUIC 与 QUIC-over-UDPFEC。
客户端通过 TLS ALPN `xu-auto` 确认服务端能力，首条会话始终从 QUIC 开始；旧 ALPN `xu`
服务端保持 QUIC，不会因为两端各自猜模式而断线。

- 客户端每 50ms 发送一个带序号的 32 字节 QUIC DATAGRAM；服务端回显序号并附上
  累计收到数，客户端据此分别计算上行和下行丢包；
- 判定使用最近 20 秒的累计快照：任一方向应收 ≥200、丢失 ≥8 且丢包率 ≥2%，
  才升级 FEC；不要求每个 2 秒窗口连续超标，避免一个好窗口清零；
- 回显乱序、迟到或重复时，只统计服务端累计收到数前进的回显，不误算下行丢包；
- 升级后保持 FEC：FEC 修复后的统计不能代表物理线路已恢复，因此不据此自动降级；
- 新通道先完成 QUIC/TLS/PSK，再经旧通道发送明确确认；失败保持当前通道；
- 已有直播流不主动关闭，新连接使用新通道；异常断线重连先回 QUIC 重新测量；
- CONNECT 握手超时会废弃当前会话并重试一次，避免“连接存活但新流无响应”永久卡住；
- 新客户端连接 v0.7.1 及更旧服务端时收不到探测回显，会保持 QUIC 并记录提示日志。

v0.7.1 修复了自动服务端把控制帧的 10 秒读取期限泄漏到普通代理流的问题。
修复前，直播等长连接会在约 10 秒后被服务端截断；现已用三路连接存活 12 秒回归验证。
同时把高丢包线路的双端认证期限提高到 20 秒，避免新 FEC 会话因重传超过 10 秒而升级失败。

v0.7.2 修复了 QUIC `PacketsLost` 被纯 ACK 包稀释、导致丢包率严重偏低的问题。
注入 10% 双向丢包时，修正后测得上下行约为 7%～12%，自动切换测试连续多次通过。
**自动测量要求服务端和客户端都升级到 v0.7.2。**

手动 `transport: quic` 或 `udpfec` 仍可锁定模式；锁定时双端必须一致。
新装建议两端都用 `auto`。升级时一键脚本保留原有 transport，已有固定配置不会被改写。

## FEC 前向纠错（v0.6，`transport: udpfec`）

架构：FEC 放在 **QUIC 之下**（`internal/fecconn` 包装 `net.PacketConn`），
重传/排序/FIN/多路复用全部交给 QUIC 本身，无手写可靠层。
数据包立即发出，每组（≤10 包或 5ms 超时）按对端报告的丢包率补 RS 修复包
（二项分布定尾：整组修不回概率 <0.5%）；干净线路零修复包。
丢包率按线上包序号统计（修复前真实丢包），上升快下降慢。

进程内中继实测（RTT 120ms，4MB 下载，`XU_BENCH=1 go test ./internal/fecconn`）：
- 20% 丢包：bbr 4.9→**19.0 Mbit/s**（3.9x），auto 14.2→19.5 Mbit/s
- 10% 丢包：auto 23.4→27.4 Mbit/s；cubic 5% 丢包提速 ~3x
- 0-1% 丢包：无收益（开销 x1.05），请用默认 quic
- 代价：20% 丢包时线上字节 x2.08

注意：手动锁定的 `udpfec` 服务端只接受 `udpfec` 客户端；`auto` 服务端同端口兼容两者。
FEC 层的包修复与丢包报告本身未认证，数据机密性/完整性由内层 QUIC 保证；
自动模式的控制报告在加密认证 QUIC 流内，但伪造 UDP 丢包报告仍可能干扰冗余计算。
Linux 真机对比：`sudo tools/netem-bench.sh ./xu`（netns + netem）。
旧 `transport: fec`（DATAGRAM 手写可靠层）已废弃：k=1 实为复制发包、
组号撞车、尾部丢包挂住等设计缺陷，勿用。

## 路线图

- [x] v0.1 QUIC 主通道 + SOCKS5 + PSK 认证
- [x] v0.2 BBR / Brutal 可切换拥塞控制
- [x] v0.3 auto 自适应拥塞控制（BBR + 有界丢包补偿）
- [ ] UDP associate 转发
- [x] v0.4-0.5 FEC 初版（已废弃，设计缺陷）
- [x] v0.6 FEC 重构为 QUIC 下层 PacketConn（transport: udpfec，20% 丢包 3.9x）
- [x] v0.7 transport:auto 双端协商、同端口双协议、丢包驱动升级与安全回退
- [x] v0.7.1 修复 auto 长连接 10 秒期限泄漏，增加坏会话重试
- [x] v0.7.2 独立序号探测修复丢包率低估，处理回显乱序
- [ ] HTTP CONNECT 入口、真证书/ACME、0-RTT
- [ ] FakeTCP/KCP 降级通道（UDP 被封锁场景）

## 安全说明

- PSK 只存于配置文件（服务端 600 权限）或环境变量 `XU_PSK`
- 自签证书 + `insecure: true` 为起步配置；生产建议域名 + ACME 真证书
- 本项目当前为原创实现，未复制 AGPL 或 PolyForm 代码；依赖库许可见 go.mod

## tsubasa 代码复用边界

tsubasa 使用 **PolyForm Noncommercial License 1.0.0**，允许个人非商业使用、修改和再分发，
但它是 source-available，不是 MIT/开源许可证。以后若直接移植其源码，移植部分及衍生代码
必须保留该许可证、原 `NOTICE` 的 Required Notice，不能再将整个 Xu 简单标为 MIT；
商业使用需另获作者授权。当前自动协商实现没有复制 tsubasa 源码，仅参考其机制。

## License

MIT（当前 Xu 自有代码；若以后引入其他许可证的模块，以相应模块声明为准）