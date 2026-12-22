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
#   XU_VER=v0.3.0       指定版本（默认最新 Release）
#   XU_MIRROR=1         强制使用 GitHub 加速镜像下载
#
# 其他子命令:
#   ... install.sh uninstall   卸载（保留配置备份）
#   ... install.sh status      查看状态
# ============================================================================
set -euo pipefail

REPO="ZhMim99/Xu"
PORT="${XU_PORT:-4433}"
CC="${XU_CC:-auto}"
MBPS="${XU_MBPS:-0}"
VER="${XU_VER:-}"
PSK="${XU_PSK:-}"
MIRROR="${XU_MIRROR:-0}"

RED='\033[31m'; GREEN='\033[32m'; YELLOW='\033[33m'; PLAIN='\033[0m'
info(){ echo -e "${GREEN}[xu]${PLAIN} $*"; }
warn(){ echo -e "${YELLOW}[xu]${PLAIN} $*"; }
die(){ echo -e "${RED}[xu] ERROR:${PLAIN} $*" >&2; exit 1; }

# ---------- 子命令 ----------
case "${1:-install}" in
  uninstall)
    [[ $EUID -eq 0 ]] || die "请以 root 运行"
    systemctl disable --now xu 2>/dev/null || true
    rm -f /etc/systemd/system/xu.service /usr/local/bin/xu
    systemctl daemon-reload
    [[ -f /etc/xu/server.yaml ]] && cp /etc/xu/server.yaml "/etc/xu/server.yaml.uninstalled.$(date +%s)"
    info "已卸载（配置备份在 /etc/xu/）"
    exit 0;;
  status)
    systemctl status xu --no-pager -l 2>/dev/null || true
    ss -ulnp 2>/dev/null | grep ":${PORT}" || true
    exit 0;;
  install) ;;
  *) die "未知子命令: $1（支持 install|uninstall|status）";;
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
fetch(){ # fetch <url> <out>
  if [[ "$DL" == curl ]]; then curl -fsSL --connect-timeout 15 --retry 2 -o "$2" "$1"
  else wget -q --timeout=20 --tries=2 -O "$2" "$1"; fi
}
fetch_text(){ if [[ "$DL" == curl ]]; then curl -fsSL --connect-timeout 15 "$1"; else wget -q --timeout=20 -O- "$1"; fi; }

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
  VER=$(fetch_text "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | grep -o '"tag_name": *"[^"]*"' | head -1 | cut -d'"' -f4 || true)
  [[ -n "$VER" ]] || VER="v0.3.0"
fi
info "版本: ${VER}  架构: linux/${ARCH}  拥塞控制: ${CC}"

# ---------- 下载（直连失败自动切换加速镜像） ----------
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
ZIP="xu-linux-${ARCH}.zip"
DIRECT="https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
MIRRORS=(
  "https://ghproxy.net/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
  "https://gh-proxy.com/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
  "https://ghfast.top/https://github.com/${REPO}/releases/download/${VER}/${ZIP}"
)
ok=0
if [[ "$MIRROR" != "1" ]]; then
  info "下载 ${ZIP} ..."
  if fetch "$DIRECT" "$TMP/$ZIP"; then ok=1; fi
fi
if [[ $ok -eq 0 ]]; then
  for m in "${MIRRORS[@]}"; do
    warn "直连失败，尝试加速镜像..."
    if fetch "$m" "$TMP/$ZIP"; then ok=1; break; fi
  done
fi
[[ $ok -eq 1 ]] || die "下载失败（直连与镜像均不可达），可手动下载后运行 deploy-server.sh"

# sha256 校验（尽力而为：校验文件下载失败不阻断）
if fetch "https://github.com/${REPO}/releases/download/${VER}/SHA256SUMS.txt" "$TMP/sums.txt" 2>/dev/null \
   || fetch "${MIRRORS[0]%$ZIP}SHA256SUMS.txt" "$TMP/sums.txt" 2>/dev/null; then
  expect=$(grep " ${ZIP}\$" "$TMP/sums.txt" | awk '{print $1}')
  actual=$(sha256sum "$TMP/$ZIP" | awk '{print $1}')
  if [[ -n "$expect" ]]; then
    [[ "$expect" == "$actual" ]] || die "SHA256 校验失败！expect=$expect actual=$actual"
    info "SHA256 校验通过"
  fi
fi

unzip -q -o "$TMP/$ZIP" -d "$TMP/pkg"
BIN="$TMP/pkg/xu-linux-${ARCH}"
[[ -f "$BIN" ]] || die "包内缺少二进制"

# ---------- 安装 ----------
info "安装到 /usr/local/bin/xu ..."
install -m 755 "$BIN" /usr/local/bin/xu
mkdir -p /etc/xu
[[ -z "$PSK" ]] && PSK="$(head -c 24 /dev/urandom | base64 | tr -d '/+=' | head -c 32)"
if [[ -f /etc/xu/server.yaml ]]; then
  cp /etc/xu/server.yaml "/etc/xu/server.yaml.bak.$(date +%s)"
  warn "已有配置备份为 /etc/xu/server.yaml.bak.*"
fi
umask 077
{
  echo "listen: \"[::]:${PORT}\""
  echo "psk: \"${PSK}\""
  echo "auth_window: 30"
  echo "dial_timeout: 10"
  echo "cc: ${CC}"
  [[ "$CC" == "brutal" ]] && echo "down_mbps: ${MBPS}"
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
echo "版本: ${VER}   监听: [::]:${PORT}/udp (双栈)   拥塞控制: ${CC}"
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
echo
warn "云服务器（AWS/GCP/甲骨文等）请在控制台安全组放行 UDP ${PORT}"
echo "管理: systemctl status xu | journalctl -u xu -f"
echo "卸载: bash <(wget -qO- https://raw.githubusercontent.com/${REPO}/main/install.sh) uninstall"
echo -e "${GREEN}=============================================${PLAIN}"