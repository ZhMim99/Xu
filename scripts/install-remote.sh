#!/usr/bin/env bash
# 从本机上传 xu 到全新服务器并远程部署（ssh 交互式输密码，脚本不存凭据）。
# 用法:
#   ./scripts/install-remote.sh <host> [--ssh-port 22] [--user root] [--port 4433] [--cc auto]
# 示例:
#   ./scripts/install-remote.sh 203.0.113.10
#   ./scripts/install-remote.sh 2001:db8::1 --ssh-port 2222 --port 4433
set -euo pipefail

HOST="${1:-}"; [[ -n "$HOST" ]] || { echo "用法: $0 <host> [--ssh-port N] [--user U] [--port N] [--cc MODE]"; exit 2; }
shift
SSH_PORT=22; USER=root; XU_PORT=4433; CC=auto
while [[ $# -gt 0 ]]; do
  case "$1" in
    --ssh-port) SSH_PORT="$2"; shift 2;;
    --user) USER="$2"; shift 2;;
    --port) XU_PORT="$2"; shift 2;;
    --cc) CC="$2"; shift 2;;
    *) echo "未知参数: $1"; exit 2;;
  esac
done

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT/dist"

echo "==> 上传到 $HOST（ssh 会提示输入密码）"
ssh -p "$SSH_PORT" -o StrictHostKeyChecking=accept-new "$USER@$HOST" "mkdir -p /root/xu"
scp -P "$SSH_PORT" xu-linux-amd64 xu-linux-arm64 "$USER@[$HOST]:/root/xu/"
scp -P "$SSH_PORT" "$ROOT/scripts/deploy-server.sh" "$USER@[$HOST]:/root/xu/"

echo "==> 远程部署（UDP $XU_PORT, cc=$CC）"
ssh -p "$SSH_PORT" "$USER@$HOST" "chmod +x /root/xu/deploy-server.sh && /root/xu/deploy-server.sh --port $XU_PORT --cc $CC"

echo "==> 完成。把上方输出的 PSK 填入客户端配置 psk 字段。"