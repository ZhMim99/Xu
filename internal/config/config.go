// Package config 定义 xu 客户端/服务端 YAML 配置。
// 凭据仅从配置文件/环境变量读取，不硬编码。
package config

import (
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"xu/internal/transport"
)

type Client struct {
	Server     string `yaml:"server"`      // 例 "[2407:xxxx::60]:4433"
	PSK        string `yaml:"psk"`         // 建议用环境变量 XU_PSK 覆盖
	SNI        string `yaml:"sni"`         // TLS ServerName
	Insecure   bool   `yaml:"insecure"`    // 自签证书时置 true
	SOCKS5     string `yaml:"socks5"`      // 本地监听，默认 127.0.0.1:10808
	AuthWindow int    `yaml:"auth_window"` // 秒，默认 30
	CC         string `yaml:"cc"`          // 拥塞控制: bbr(默认)/cubic/brutal
	UpMbps     int    `yaml:"up_mbps"`     // brutal: 本端发送带宽 Mbps（客户端=上行）
	Transport  string `yaml:"transport"`   // quic(缺省兼容)/auto(新配置默认)/udpfec
}

type Server struct {
	Listen      string `yaml:"listen"` // 默认 "[::]:4433" (双栈)
	PSK         string `yaml:"psk"`
	TLSCert     string `yaml:"tls_cert"` // PEM 证书路径；空则自签
	TLSKey      string `yaml:"tls_key"`  // PEM 私钥路径
	AuthWindow  int    `yaml:"auth_window"`
	DialTimeout int    `yaml:"dial_timeout"` // 目标拨号超时秒数，默认 10
	CC          string `yaml:"cc"`           // 拥塞控制: bbr(默认)/cubic/brutal
	DownMbps    int    `yaml:"down_mbps"`    // brutal: 服务端发送(下行)带宽 Mbps
	Transport   string `yaml:"transport"`    // quic(缺省兼容)/auto(新配置默认)/udpfec
}

func LoadClient(path string) (*Client, error) {
	c := &Client{SOCKS5: "127.0.0.1:10808", AuthWindow: 30, CC: "auto", Transport: "quic"}
	if err := loadYAML(path, c); err != nil {
		return nil, err
	}
	if env := os.Getenv("XU_PSK"); env != "" {
		c.PSK = env
	}
	if c.Server == "" || c.PSK == "" {
		return nil, fmt.Errorf("config: client 需要 server 与 psk（psk 可用环境变量 XU_PSK）")
	}
	if err := validateTransport(c.Transport); err != nil {
		return nil, err
	}
	return c, nil
}

func LoadServer(path string) (*Server, error) {
	s := &Server{Listen: "[::]:4433", AuthWindow: 30, DialTimeout: 10, CC: "auto", Transport: "quic"}
	if err := loadYAML(path, s); err != nil {
		return nil, err
	}
	if env := os.Getenv("XU_PSK"); env != "" {
		s.PSK = env
	}
	if s.PSK == "" {
		return nil, fmt.Errorf("config: server 需要 psk（可用环境变量 XU_PSK）")
	}
	if err := validateTransport(s.Transport); err != nil {
		return nil, err
	}
	return s, nil
}

func validateTransport(mode string) error {
	switch mode {
	case "auto", "quic", "udpfec":
		return nil
	case "fec":
		return fmt.Errorf("config: transport=fec 已废弃，请使用 auto 或 udpfec")
	default:
		return fmt.Errorf("config: 未知 transport %q（支持 auto|quic|udpfec）", mode)
	}
}

func loadYAML(path string, out any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(b, out); err != nil {
		return fmt.Errorf("config: %s: %w", path, err)
	}
	return nil
}

func (s *Server) AuthWindowDur() time.Duration { return time.Duration(s.AuthWindow) * time.Second }
func (c *Client) AuthWindowDur() time.Duration { return time.Duration(c.AuthWindow) * time.Second }

func (s *Server) DialTimeoutDur() time.Duration {
	return time.Duration(s.DialTimeout) * time.Second
}

// TLSCertificate 读取配置的证书，未配置则生成自签证书。
func (s *Server) TLSCertificate() (tls.Certificate, error) {
	if s.TLSCert != "" && s.TLSKey != "" {
		return tls.LoadX509KeyPair(s.TLSCert, s.TLSKey)
	}
	return transport.GenerateSelfSigned("xu")
}

// EncodePEM 辅助函数：将自签证书导出（用于 gen-cert 子命令）。
func EncodeCertPEM(cert tls.Certificate) []byte {
	var out []byte
	for _, der := range cert.Certificate {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return out
}
