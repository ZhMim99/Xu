// Package transport 提供 QUIC 传输层封装。
// xu v0 使用真 TLS 1.3 + ALPN "xu"；无 root、无驱动、跨平台。
// 后续阶段将在此抽象下增加 faketcp/kcp 降级通道。
package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"time"

	"github.com/sagernet/quic-go"
	congestion1 "github.com/sagernet/sing-quic/congestion_meta1"
	congestion "github.com/sagernet/sing-quic/congestion_meta2"
	hyCC "github.com/sagernet/sing-quic/hysteria/congestion"
	singlogger "github.com/sagernet/sing/common/logger"

	"xu/internal/fecconn"
)

const (
	ALPN     = "xu"      // v0.6：纯 QUIC 或纯 FEC，由两端配置决定
	ALPNAuto = "xu-auto" // v0.7：服务端同端口支持 QUIC/FEC，客户端可自动切换
)

func autoALPN(mode string) []string {
	if mode == "auto" {
		return []string{ALPNAuto, ALPN}
	}
	return []string{ALPN}
}

func NegotiatedAuto(conn *quic.Conn) bool {
	return conn.ConnectionState().TLS.NegotiatedProtocol == ALPNAuto
}

func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                 60 * time.Second,
		KeepAlivePeriod:                15 * time.Second,
		MaxIncomingStreams:             1024,
		MaxIncomingUniStreams:          0,
		EnableDatagrams:                true, // fec transport 依赖 RFC 9221
		InitialStreamReceiveWindow:     8 * 1024 * 1024,
		MaxStreamReceiveWindow:         32 * 1024 * 1024,
		InitialConnectionReceiveWindow: 16 * 1024 * 1024,
		MaxConnectionReceiveWindow:     64 * 1024 * 1024,
	}
}

// GenerateSelfSigned 生成自签 P-256 证书（开发/无域名场景）。
func GenerateSelfSigned(hosts ...string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "xu"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	for _, h := range hosts {
		tmpl.DNSNames = append(tmpl.DNSNames, h)
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// ServerTLS 构造服务端 TLS 配置。
func ServerTLS(cert tls.Certificate, modes ...string) *tls.Config {
	protos := []string{ALPN}
	if len(modes) > 0 && modes[0] == "auto" {
		protos = []string{ALPNAuto, ALPN}
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   protos,
		MinVersion:   tls.VersionTLS13,
	}
}

// ClientTLS 构造客户端 TLS 配置。insecure 用于自签证书测试。
// auto 把 ALPNAuto 放在前面；旧服务端会协商 ALPN，禁用 FEC 切换。
func ClientTLS(serverName string, insecure bool, modes ...string) *tls.Config {
	mode := ""
	if len(modes) > 0 {
		mode = modes[0]
	}
	return &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: insecure, //nolint:gosec // 显式配置项，生产建议真证书
		NextProtos:         autoALPN(mode),
		MinVersion:         tls.VersionTLS13,
	}
}

// Listen 在 addr 上启动 QUIC 监听。
func Listen(addr string, tlsConf *tls.Config) (*quic.Listener, error) {
	return quic.ListenAddr(addr, tlsConf, quicConfig())
}

// Dial 建立到服务端的 QUIC 连接（0-RTT 可后续启用）。
func Dial(ctx context.Context, addr string, tlsConf *tls.Config) (*quic.Conn, error) {
	return quic.DialAddr(ctx, addr, tlsConf, quicConfig())
}

func fecQUICConfig() *quic.Config {
	c := quicConfig()
	c.InitialPacketSize = 1200 // 线上再加 fecconn.Overhead 字节
	c.DisablePathMTUDiscovery = true
	return c
}

// ListenFEC 同 Listen，但 QUIC 包经过 fecconn。socket 随进程退出释放。
func ListenFEC(addr string, tlsConf *tls.Config) (*quic.Listener, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp", ua)
	if err != nil {
		return nil, err
	}
	fc := fecconn.Wrap(pc)
	ln, err := quic.Listen(fc, tlsConf, fecQUICConfig())
	if err != nil {
		fc.Close()
	}
	return ln, err
}

// DialFEC 同 Dial，但 QUIC 包经过 fecconn。连接结束时关闭 socket。
func DialFEC(ctx context.Context, addr string, tlsConf *tls.Config) (*quic.Conn, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, err
	}
	fc := fecconn.Wrap(pc)
	conn, err := quic.Dial(ctx, fc, ua, tlsConf, fecQUICConfig())
	if err != nil {
		fc.Close()
		return nil, err
	}
	context.AfterFunc(conn.Context(), func() {
		time.Sleep(time.Second) // 让 CONNECTION_CLOSE 发出去
		fc.Close()
	})
	return conn, nil
}

// SetCC 设置连接的拥塞控制。
// cc: "bbr"(默认，带宽模型) / "cubic"(保守回退) / "brutal"(定速发送，抗高丢包)。
// mbps 仅 brutal 模式使用：声明的本端发送带宽（Mbps）。0 时 brutal 回退为 bbr。
// brutal 为 Hysteria 同款机制：按声明带宽/实测 ACK 率定速发包，丢包不退让，
// 适合高延迟高丢包线路；带宽应设为实际链路可用上行（过高会自我拥塞）。
func SetCC(conn *quic.Conn, cc string, mbps int) {
	switch cc {
	case "auto":
		conn.SetCongestionControl(NewAutoCC(conn.InitialPacketSize()))
		return
	case "brutal":
		if mbps > 0 {
			conn.SetCongestionControl(hyCC.NewBrutalSender(uint64(mbps)*125000, conn.InitialPacketSize(), false, singlogger.NOP()))
			return
		}
		fallthrough // mbps 未配置时回退 bbr
	case "", "bbr":
		conn.SetCongestionControl(congestion.NewBbrSenderWithProfile(conn.InitialPacketSize(), congestion.ProfileStandard))
	case "cubic":
		conn.SetCongestionControl(congestion1.NewCubicSender(congestion1.DefaultClock{}, conn.InitialPacketSize(), false))
	}
	// 其他值：保持库默认
}

// SetBBR 兼容旧调用：等价 SetCC(conn, cc, 0)。
func SetBBR(conn *quic.Conn, cc string) { SetCC(conn, cc, 0) }
