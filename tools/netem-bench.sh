#!/usr/bin/env bash
# 用两个 network namespace + netem 对比 transport: quic 与 udpfec。
# 用法: go build -o xu ./cmd/xu && sudo tools/netem-bench.sh ./xu
# 可调: LOSS="0 5 20" DELAY=60ms RATE=100mbit SIZE_MB=20
set -euo pipefail
BIN=$(realpath "${1:?用法: $0 <xu 二进制>}")
LOSS=${LOSS:-"0 1 5 10 20 30"}; DELAY=${DELAY:-60ms}; RATE=${RATE:-100mbit}; SIZE_MB=${SIZE_MB:-20}
S=xubench-s; C=xubench-c; D=$(mktemp -d)
cleanup() {
  for n in $S $C; do ip netns pids $n 2>/dev/null | xargs -r kill 2>/dev/null || true; ip netns del $n 2>/dev/null || true; done
  rm -rf "$D"
}
trap cleanup EXIT
cleanup; mkdir -p "$D"
ip netns add $S; ip netns add $C
ip link add vs netns $S type veth peer name vc netns $C
ip -n $S addr add 10.77.0.1/24 dev vs; ip -n $C addr add 10.77.0.2/24 dev vc
for x in "$S vs" "$C vc"; do set -- $x; ip -n $1 link set lo up; ip -n $1 link set $2 up; done
dd if=/dev/urandom of="$D/big" bs=1M count="$SIZE_MB" status=none
head -c 65536 /dev/urandom > "$D/small"
ip netns exec $S python3 -m http.server 8000 --bind 127.0.0.1 -d "$D" >/dev/null 2>&1 &

printf '%-8s %-6s %12s %14s %10s\n' transport loss 'down Mbit/s' '64KB p50 (s)' 'wire x'
for loss in $LOSS; do
  for x in "$S vs" "$C vc"; do set -- $x
    ip netns exec $1 tc qdisc replace dev $2 root netem delay $DELAY loss $loss% rate $RATE limit 2000
  done
  for t in quic udpfec; do
    printf 'listen: "10.77.0.1:4433"\npsk: bench-only-psk\ntransport: %s\n' $t > "$D/s.yaml"
    printf 'server: "10.77.0.1:4433"\npsk: bench-only-psk\nsni: xu\ninsecure: true\nsocks5: "127.0.0.1:10808"\ntransport: %s\n' $t > "$D/c.yaml"
    ip netns exec $S "$BIN" server -c "$D/s.yaml" >"$D/s.log" 2>&1 & sp=$!
    ip netns exec $C "$BIN" client -c "$D/c.yaml" >"$D/c.log" 2>&1 & cp=$!
    sleep 1
    get() { ip netns exec $C curl -s -o /dev/null --max-time 60 -x socks5h://127.0.0.1:10808 -w "$1" "http://127.0.0.1:8000/$2" || true; }
    get '' small
    tx() { ip netns exec $S cat /sys/class/net/vs/statistics/tx_bytes 2>/dev/null || ip -n $S -s link show vs | awk '/TX:/{getline; print $1}'; }
    b0=$(tx); read -r speed got < <(get '%{speed_download} %{size_download}\n' big); b1=$(tx)
    p50=$(for i in $(seq 11); do get '%{time_total}\n' small; done | sort -n | sed -n 6p)
    awk -v t=$t -v l=$loss -v s="${speed:-0}" -v p="$p50" -v w=$((b1-b0)) -v g="${got:-0}" \
      'BEGIN{printf "%-8s %-6s %12.1f %14.3f %10.2f\n", t, l"%", s*8/1e6, p, g?w/g:0}'
    kill $sp $cp; wait $sp $cp 2>/dev/null || true
  done
done
