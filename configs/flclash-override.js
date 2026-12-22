// FlClash 覆写脚本（JavaScript）：在现有订阅上追加 xu 节点
// FlClash → 工具/覆写 → 添加脚本覆写，粘贴本文件内容。
// 前提：本机已运行 xu client（SOCKS5 127.0.0.1:10808）。
function main(config) {
  const xu = {
    name: "xu-quic",
    type: "socks5",
    server: "127.0.0.1",
    port: 10808,
    udp: false, // xu v0 仅转发 TCP；UDP 走其他节点或直连
  };
  config.proxies = config.proxies || [];
  if (!config.proxies.some((p) => p.name === xu.name)) {
    config.proxies.push(xu);
  }
  for (const g of config["proxy-groups"] || []) {
    if (Array.isArray(g.proxies) && !g.proxies.includes(xu.name)) {
      g.proxies.unshift(xu.name); // 放到各组首位，手动选择即可用
    }
  }
  return config;
}