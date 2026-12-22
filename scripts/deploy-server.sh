#!/usr/bin/env bash
# xu 服务端一键部署（Debian/Ubuntu，root 运行，全新服务器开箱即用）
# 用法: ./deploy-server.sh [--port 4433] [--psk <密钥>] [--cc auto|bbr|brutal|cubic] [--mbps N] [--transport auto|quic|udpfec]
# 默认 cc=auto + transport=auto：自动拥塞控制，并按双向实测丢包协商 QUIC/FEC。
# 不传 --psk 时自动生成随机密钥；密钥只写入 /etc/xu/server.yaml (600)。
set -euo pipefail

PORT=4433
PSK="${XU_PSK:-}"
CC=auto
MBPS=0
TRANSPORT="${XU_TRANSPORT:-auto}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --port) PORT="$2"; shift 2;;
    --psk) PSK="$2"; shift 2;;
    --cc) CC="$2"; shift 2;;
    --mbps) MBPS="$2"; shift 2;;
    --transport) TRANSPORT="$2"; shift 2;;
    *) echo "未知参数: $1"; exit 2;;
  esac
done
case "$CC" in auto|bbr|brutal|cubic) ;; *) echo "--cc 仅支持 auto|bbr|brutal|cubic"; exit 2;; esac
case "$TRANSPORT" in auto|quic|udpfec) ;; *) echo "--transport 仅支持 auto|quic|udpfec"; exit 2;; esac
if [[ "$CC" == "brutal" && "$MBPS" -le 0 ]]; then
  echo "--cc brutal 需要 --mbps 声明下行带宽（建议先用默认 auto）"; exit 2
fi

[[ $EUID -eq 0 ]] || { echo "请以 root 运行"; exit 1; }
BIN_DIR="$(cd "$(dirname "$0")" && pwd)"

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64) BIN="$BIN_DIR/xu-linux-amd64";;
  aarch64) BIN="$BIN_DIR/xu-linux-arm64";;
  *) echo "不支持的架构: $ARCH"; exit 1;;
esac
[[ -f "$BIN" ]] || { echo "缺少二进制 $BIN"; exit 1; }

install -m 755 "$BIN" /usr/local/bin/xu
mkdir -p /etc/xu

if [[ -z "$PSK" ]]; then
  PSK="$(head -c 24 /dev/urandom | base64 | tr -d '/+=' | head -c 32)"
fi

if [[ -f /etc/xu/server.yaml ]]; then
  cp /etc/xu/server.yaml "/etc/xu/server.yaml.bak.$(date +%s)"
  [[ -z "${XU_PSK:-}" ]] && PSK="$(grep '^psk:' /etc/xu/server.yaml | head -1 | sed 's/^psk: *"\(.*\)"/\1/' || true)"
  [[ -z "${XU_TRANSPORT:-}" ]] && TRANSPORT="$(grep '^transport:' /etc/xu/server.yaml | head -1 | awk '{print $2}' || true)" && TRANSPORT="${TRANSPORT:-auto}"
fi
umask 077
{
  echo "listen: \"[::]:${PORT}\""
  echo "psk: \"${PSK}\""
  echo "auth_window: 30"
  echo "dial_timeout: 10"
  echo "cc: ${CC}"
  echo "transport: ${TRANSPORT}"
  [[ "$CC" == "brutal" ]] && echo "down_mbps: ${MBPS}"
} > /etc/xu/server.yaml

cat > /etc/systemd/system/xu.service <<'EOF'
[Unit]
Description=xu QUIC tunnel server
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
systemctl enable --now xu.service
systemctl restart xu.service

# 放行 UDP 端口（仅当对应防火墙工具存在且启用时）
if command -v ufw >/dev/null && ufw status | grep -q "Status: active"; then
  ufw allow "${PORT}/udp" comment "xu QUIC"
fi
if command -v nft >/dev/null && nft list ruleset 2>/dev/null | grep -q "hook input"; then
  nft add rule inet filter input udp dport "${PORT}" accept 2>/dev/null || true
fi

sleep 1
systemctl --no-pager --lines=5 status xu.service || true
V4=$(curl -4 -s --max-time 5 https://api.ipify.org 2>/dev/null || true)
V6=$(curl -6 -s --max-time 5 https://api64.ipify.org 2>/dev/null || true)
echo
echo "================ 部署完成 ================"
echo "监听: [::]:${PORT}/udp (IPv4+IPv6 双栈)  拥塞控制: ${CC}  传输: ${TRANSPORT}"
echo "PSK: ${PSK}"
[[ -n "$V4" ]] && echo "客户端 server 可填: ${V4}:${PORT}"
[[ -n "$V6" ]] && echo "客户端 server 可填: [${V6}]:${PORT}"
echo "云服务器请在控制台安全组放行 UDP ${PORT}"
echo "查看日志: journalctl -u xu -f"
echo "=========================================="