#!/usr/bin/env bash
# ============================================================================
# Xu 一键安装脚本（服务器端零交互）
#
# 用法（root 或 sudo）:
#   bash <(wget -qO- https://raw.githubusercontent.com/ZhMim99/Xu/main/install.sh)
#   bash <(curl -fsSL https://raw.githubusercontent.com/ZhMim99/Xu/main/install.sh)
#
# 可选环境变量:
#   XU_PORT=4433        监听 UDP 端口
#   XU_PSK=xxx          指定 PSK（默认自动生成随机密钥）
#   XU_CC=auto          拥塞控制 auto|bbr|brutal|cubic（默认 auto 自适应）
#   XU_MBPS=40          cc=brutal 时的下行带宽声明
#   XU_VER=v0.7.2       指定版本（默认最新 Release）
#   XU_MIRROR=1         强制使用 GitHub 加速镜像下载
#   XU_TRANSPORT=auto    传输通道 auto(默认)/quic/udpfec（仅手动锁定才需双端一致）
#
# 其他子命令:
#   ... install.sh version     显示已装版本并对比最新版（提示是否需升级）
#   ... install.sh uninstall   卸载（保留配置备份）
#   ... install.sh status      查看状态
#
# 升级: 重跑 install 即自动升级到最新 Release（保留 PSK/端口/cc，客户端无需改动）
# ============================================================================
set -euo pipefail
# 任何未捕获错误都打印出错行号，绝不静默退出
trap 'echo -e "\033[31m[xu] 脚本第 ${LINENO} 行执行失败（命令退出码 $?），请把本行反馈给开发者\033[0m" >&2' ERR

REPO="ZhMim99/Xu"
PORT="${XU_PORT:-4433}"
CC="${XU_CC:-auto}"
MBPS="${XU_MBPS:-0}"
VER="${XU_VER:-}"
PSK="${XU_PSK:-}"
MIRROR="${XU_MIRROR:-0}"
TRANSPORT="${XU_TRANSPORT:-auto}"

RED='\033[31m'; GREEN='\033[32m'; YELLOW='\033[33m'; PLAIN='\033[0m'
info(){ echo -e "${GREEN}[xu]${PLAIN} $*"; }
warn(){ echo -e "${YELLOW}[xu]${PLAIN} $*"; }
die(){ echo -e "${RED}[xu] ERROR:${PLAIN} $*" >&2; exit 1; }

# ---------- 子命令 ----------
latest_ver(){ # 查询最新 Release tag（失败回退空）
  local t=""
  if command -v curl >/dev/null; then
    t=$(curl -fsSL --connect-timeout 10 "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | grep -o '"tag_name": *"[^"]*"' | head -1 | cut -d'"' -f4 || true)
  elif command -v wget >/dev/null; then
    t=$(wget -q --timeout=15 -O- "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | grep -o '"tag_name": *"[^"]*"' | head -1 | cut -d'"' -f4 || true)
  fi
  echo "$t"
}
installed_ver(){ # 已装版本: 优先版本标记文件，回退二进制自报
  if [[ -f /etc/xu/version ]]; then cat /etc/xu/version; return; fi
  if [[ -x /usr/local/bin/xu ]]; then /usr/local/bin/xu version 2>/dev/null | awk '{print "v"$2}'; return; fi
  echo ""
}

case "${1:-install}" in
  version)
    cur="$(installed_ver)"
    if [[ -z "$cur" ]]; then warn "未安装 xu"; else info "已安装版本: ${cur}"; fi
    latest="$(latest_ver)"
    if [[ -z "$latest" ]]; then
      warn "无法查询最新版本（网络问题），请稍后重试"
    elif [[ -z "$cur" ]]; then
      info "最新版本: ${latest}（运行 install 安装）"
    elif [[ "$cur" == "$latest" ]]; then
      info "最新版本: ${latest} —— 已是最新，无需升级 ✔"
    else
      warn "最新版本: ${latest} —— 有新版！升级命令（PSK 保留，客户端无需改动）:"
      echo "  bash <(wget -qO- https://raw.githubusercontent.com/${REPO}/main/install.sh)"
    fi
    exit 0;;
  uninstall)
    [[ $EUID -eq 0 ]] || die "请以 root 运行"
    systemctl disable --now xu 2>/dev/null || true
    rm -f /etc/systemd/system/xu.service /usr/local/bin/xu /etc/xu/version
    systemctl daemon-reload
    [[ -f /etc/xu/server.yaml ]] && cp /etc/xu/server.yaml "/etc/xu/server.yaml.uninstalled.$(date +%s)"
    info "已卸载（配置备份在 /etc/xu/）"
    exit 0;;
  status)
    cur="$(installed_ver)"; [[ -n "$cur" ]] && info "版本: ${cur}"
    systemctl status xu --no-pager -l 2>/dev/null || true
    ss -ulnp 2>/dev/null | grep ":${PORT}" || true
    exit 0;;
  install) ;;
  *) die "未知子命令: $1（支持 install|version|status|uninstall）";;
esac

# ---------- 环境检查 ----------
[[ $EUID -eq 0 ]] || die "请以 root 运行: sudo bash <(wget -qO- ...)"
command -v systemctl >/dev/null || die "需要 systemd（Debian/Ubuntu/CentOS 等主流发行版）"

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH=amd64;;
  aarch64|arm64) ARCH=arm64;;
  *) die "不支持的架构: $ARCH";;
esac
case "$CC" in auto|bbr|brutal|cubic) ;; *) die "XU_CC 仅支持 auto|bbr|brutal|cubic";; esac
case "$TRANSPORT" in auto|quic|udpfec) ;; *) die "XU_TRANSPORT 仅支持 auto|quic|udpfec";; esac
[[ "$CC" == "brutal" && "$MBPS" -le 0 ]] && die "cc=brutal 需设置 XU_MBPS（建议默认 auto）"

# 下载工具
DL=""
if command -v curl >/dev/null; then DL=curl
elif command -v wget >/dev/null; then DL=wget
else
  info "安装 curl..."
  if command -v apt-get >/dev/null; then apt-get update -qq && apt-get install -y -qq curl unzip
  elif command -v yum >/dev/null; then yum install -y -q curl unzip
  elif command -v dnf >/dev/null; then dnf install -y -q curl unzip
  else die "请先安装 curl"; fi
  DL=curl
fi
fetch(){ # fetch <url> <out>  下载失败返回 1；|| rc=$? 防止 set -e 提前退出
  rm -f "$2" 2>/dev/null || true
  local rc=0
  if [[ "$DL" == curl ]]; then
    curl -fsSL --connect-timeout 10 --max-time 120 --retry 1 -o "$2" "$1" 2>/dev/null || rc=$?
  else
    wget -q --timeout=15 --tries=1 -O "$2" "$1" 2>/dev/null || rc=$?
  fi
  if [[ $rc -ne 0 || ! -s "$2" ]]; then rm -f "$2" 2>/dev/null || true; return 1; fi
  return 0
}
fetch_text(){ if [[ "$DL" == curl ]]; then curl -fsSL --connect-timeout 10 --max-time 30 "$1" 2>/dev/null; else wget -q --timeout=15 --tries=1 -O- "$1" 2>/dev/null; fi; }

# unzip 保障
if ! command -v unzip >/dev/null; then
  info "安装 unzip..."
  if command -v apt-get >/dev/null; then apt-get install -y -qq unzip
  elif command -v yum >/dev/null; then yum install -y -q unzip
  elif command -v dnf >/dev/null; then dnf install -y -q unzip
  else die "请先安装 unzip"; fi
fi

# ---------- 版本解析 ----------
if [[ -z "$VER" ]]; then
  info "查询最新版本..."
  # 通道1: releases/latest API
  VER=$(fetch_text "https://api.github.com/repos/${REPO}/releases/latest" | grep -o '"tag_name": *"[^"]*"' | head -1 | cut -d'"' -f4 || true)
  # 通道2: releases 列表取第一个 tag（latest 接口偶发缓存/限流）
  if [[ -z "$VER" ]]; then
    VER=$(fetch_text "https://api.github.com/repos/${REPO}/releases?per_page=1" | grep -o '"tag_name": *"[^"]*"' | head -1 | cut -d'"' -f4 || true)
  fi
  # 通道3: releases/latest 网页重定向 Location 中的 tag
  if [[ -z "$VER" && "$DL" == curl ]]; then
    VER=$(curl -fsSI --connect-timeout 10 "https://github.com/${REPO}/releases/latest" 2>/dev/null | grep -i '^location:' | grep -o 'tag/v[0-9][^[:space:]]*' | cut -d/ -f2 | tr -d '\r' || true)
  fi
  if [[ -z "$VER" ]]; then
    die "无法查询最新版本（GitHub API 与网页均不可达）。
  指定版本安装: XU_VER=v0.7.2 bash <(wget -qO- https://raw.githubusercontent.com/${REPO}/main/install.sh)
  或查看 https://github.com/${REPO}/releases 后手动指定 XU_VER"
  fi
fi
info "版本: ${VER}  架构: linux/${ARCH}  拥塞控制: ${CC}  传输: ${TRANSPORT}"

# ---------- 下载（直连失败自动切换加速镜像；显式容错，任何失败都有提示） ----------
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
ZIP="xu-linux-${ARCH}.zip"
DIRECT="https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
MIRRORS=(
  "https://ghproxy.net/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
  "https://gh-proxy.com/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
  "https://ghfast.top/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
  "https://mirror.ghproxy.com/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
)
ok=0
if [[ "$MIRROR" != "1" ]]; then
  info "下载 ${ZIP}（直连，超时 25s）..."
  if fetch "$DIRECT" "$TMP/$ZIP" || false; then ok=1; fi
  [[ $ok -eq 1 ]] || warn "直连失败（国内服务器常见），自动尝试加速镜像..."
fi
if [[ $ok -eq 0 ]]; then
  for m in "${MIRRORS[@]}"; do
    info "镜像: ${m%%/https*} ..."
    if fetch "$m" "$TMP/$ZIP" || false; then ok=1; break; fi
    warn "该镜像不可用，换下一个..."
  done
fi
if [[ $ok -eq 0 ]]; then
  echo
  die "下载失败（直连与全部镜像均不可达）。排查:
  1) 服务器能否出网: curl -sI https://www.baidu.com | head -1
  2) 手动指定镜像重试: XU_MIRROR=1 bash <(wget -qO- https://raw.githubusercontent.com/${REPO}/main/install.sh)
  3) 手动安装: 从 https://github.com/${REPO}/releases/latest 下载 ${ZIP}
     传到服务器解压后运行其中的 deploy-server.sh"
fi
info "下载完成 ($(du -h "$TMP/$ZIP" | cut -f1))"

# sha256 校验（尽力而为：校验文件下载失败/无记录均不阻断）
info "校验 SHA256..."
if fetch "https://github.com/${REPO}/releases/download/${VER}/SHA256SUMS.txt" "$TMP/sums.txt" \
   || fetch "${MIRRORS[0]%$ZIP}SHA256SUMS.txt" "$TMP/sums.txt"; then
  expect=$(grep " ${ZIP}\$" "$TMP/sums.txt" | awk '{print $1}' || true)
  actual=$(sha256sum "$TMP/$ZIP" | awk '{print $1}')
  if [[ -n "$expect" ]]; then
    [[ "$expect" == "$actual" ]] || die "SHA256 校验失败！expect=$expect actual=$actual"
    info "SHA256 校验通过"
  else
    warn "校验文件中无本包记录，跳过校验"
  fi
else
  warn "SHA256SUMS.txt 下载失败，跳过校验"
fi

info "解压..."
unzip -q -o "$TMP/$ZIP" -d "$TMP/pkg" || die "解压失败（安装包可能损坏），请重跑"
BIN="$TMP/pkg/xu-linux-${ARCH}"
[[ -f "$BIN" ]] || die "包内缺少二进制"

# ---------- 安装 / 升级 ----------
mkdir -p /etc/xu
OLD_VER="$(installed_ver)"
if [[ -n "$OLD_VER" ]]; then
  if [[ "$OLD_VER" == "$VER" && "${XU_FORCE:-0}" != "1" ]]; then
    info "已安装 ${OLD_VER}，与目标版本相同，无需升级（强制重装: XU_FORCE=1）"
    systemctl restart xu 2>/dev/null || true
    exit 0
  fi
  info "升级: ${OLD_VER} -> ${VER}"
  # 升级保留现有 PSK 与 cc/端口配置（除非显式传参覆盖）
  if [[ -f /etc/xu/server.yaml ]]; then
    cp /etc/xu/server.yaml "/etc/xu/server.yaml.bak.$(date +%s)"
    [[ -z "${XU_PSK:-}" ]] && PSK="$(grep '^psk:' /etc/xu/server.yaml | head -1 | sed 's/^psk: *"\(.*\)"/\1/' || true)"
    [[ -z "${XU_CC:-}" ]] && CC="$(grep '^cc:' /etc/xu/server.yaml | head -1 | awk '{print $2}' || true)" && CC="${CC:-auto}"
    [[ -z "${XU_PORT:-}" ]] && PORT="$(grep '^listen:' /etc/xu/server.yaml | head -1 | grep -o ':[0-9]*"$' | tr -d ':"' || true)" && PORT="${PORT:-4433}"
    [[ -z "${XU_MBPS:-}" || "${XU_MBPS}" == "0" ]] && MBPS="$(grep '^down_mbps:' /etc/xu/server.yaml | head -1 | awk '{print $2}' || true)" && MBPS="${MBPS:-0}"
    [[ -z "${XU_TRANSPORT:-}" ]] && TRANSPORT="$(grep '^transport:' /etc/xu/server.yaml | head -1 | awk '{print $2}' || true)"
    info "已保留现有 PSK / cc=${CC} / 端口=${PORT} / transport=${TRANSPORT:-quic}（客户端无需改动）"
  fi
fi
info "安装到 /usr/local/bin/xu ..."
install -m 755 "$BIN" /usr/local/bin/xu
echo "$VER" > /etc/xu/version
[[ -z "$PSK" ]] && PSK="$(head -c 24 /dev/urandom | base64 | tr -d '/+=' | head -c 32)"
umask 077
{
  echo "listen: \"[::]:${PORT}\""
  echo "psk: \"${PSK}\""
  echo "auth_window: 30"
  echo "dial_timeout: 10"
  echo "cc: ${CC}"
  [[ "$CC" == "brutal" ]] && echo "down_mbps: ${MBPS}"
  echo "transport: ${TRANSPORT}"
} > /etc/xu/server.yaml

cat > /etc/systemd/system/xu.service <<'EOF'
[Unit]
Description=Xu QUIC tunnel server
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/xu server -c /etc/xu/server.yaml
Restart=on-failure
RestartSec=3
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/etc/xu
ProtectHome=true

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable xu >/dev/null 2>&1
systemctl restart xu

# ---------- 防火墙（本机层，存在才动） ----------
if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q "Status: active"; then
  ufw allow "${PORT}/udp" comment "xu QUIC" >/dev/null && info "ufw 已放行 UDP ${PORT}"
fi
if command -v firewall-cmd >/dev/null && firewall-cmd --state 2>/dev/null | grep -q running; then
  firewall-cmd --permanent --add-port="${PORT}/udp" >/dev/null && firewall-cmd --reload >/dev/null
  info "firewalld 已放行 UDP ${PORT}"
fi
if command -v nft >/dev/null && nft list ruleset 2>/dev/null | grep -q "hook input"; then
  nft add rule inet filter input udp dport "${PORT}" accept 2>/dev/null || true
fi

# ---------- 验证 ----------
sleep 1
systemctl is-active xu >/dev/null || { journalctl -u xu -n 20 --no-pager; die "服务启动失败"; }
ss -ulnp 2>/dev/null | grep -q ":${PORT}" || warn "端口检测异常，请查看 journalctl -u xu"

V4=$(fetch_text "https://api.ipify.org" 2>/dev/null || true)
V6=$(fetch_text "https://api64.ipify.org" 2>/dev/null || true)

echo
echo -e "${GREEN}================ Xu 安装完成 ================${PLAIN}"
echo "版本: ${VER}   监听: [::]:${PORT}/udp (双栈)   拥塞控制: ${CC}   传输: ${TRANSPORT}"
echo
echo -e "${YELLOW}PSK: ${PSK}${PLAIN}"
[[ -n "$V4" ]] && echo "客户端 server 填: ${V4}:${PORT}"
[[ -n "$V6" ]] && echo "客户端 server 填: [${V6}]:${PORT}"
echo
echo "客户端配置示例 (configs/client.yaml):"
echo "  server: \"$([ -n "$V6" ] && echo "[${V6}]" || echo "${V4}"):${PORT}\""
echo "  psk: \"${PSK}\""
echo "  sni: \"xu\""
echo "  insecure: true"
echo "  socks5: \"127.0.0.1:10808\""
echo "  cc: auto"
echo "  transport: auto"
echo
warn "云服务器（AWS/GCP/甲骨文等）请在控制台安全组放行 UDP ${PORT}"
echo "查版本/升级: bash <(wget -qO- https://raw.githubusercontent.com/${REPO}/main/install.sh) version"
echo "管理: systemctl status xu | journalctl -u xu -f"
echo "卸载: bash <(wget -qO- https://raw.githubusercontent.com/${REPO}/main/install.sh) uninstall"
echo -e "${GREEN}=============================================${PLAIN}"