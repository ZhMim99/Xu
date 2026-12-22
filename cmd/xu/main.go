// xu — QUIC 优先的加密隧道代理（客户端 + 服务端单二进制）。
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"xu/internal/client"
	"xu/internal/config"
	"xu/internal/server"
	"xu/internal/transport"
)

const version = "0.7.2"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "client":
		fs := flag.NewFlagSet("client", flag.ExitOnError)
		cfgPath := fs.String("c", "configs/client.yaml", "配置文件路径")
		fs.Parse(os.Args[2:])
		var cfg *config.Client
		cfg, err = config.LoadClient(*cfgPath)
		if err == nil {
			err = client.New(cfg).Run(ctx)
		}
	case "server":
		fs := flag.NewFlagSet("server", flag.ExitOnError)
		cfgPath := fs.String("c", "configs/server.yaml", "配置文件路径")
		fs.Parse(os.Args[2:])
		var cfg *config.Server
		cfg, err = config.LoadServer(*cfgPath)
		if err == nil {
			err = server.New(cfg).Run(ctx)
		}
	case "gen-cert":
		err = genCert(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println("xu", version)
		return
	default:
		usage()
		os.Exit(2)
	}
	if err != nil && ctx.Err() == nil {
		log.Fatalf("xu: %v", err)
	}
}

func genCert(args []string) error {
	fs := flag.NewFlagSet("gen-cert", flag.ExitOnError)
	outCert := fs.String("cert", "xu-cert.pem", "证书输出路径")
	outKey := fs.String("key", "xu-key.pem", "私钥输出路径")
	host := fs.String("host", "xu", "证书 DNS 名")
	fs.Parse(args)
	cert, err := transport.GenerateSelfSigned(*host)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*outCert, config.EncodeCertPEM(cert), 0o644); err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(cert.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(*outKey, keyPEM, 0o600); err != nil {
		return err
	}
	fmt.Printf("已生成 %s / %s（自签，客户端需 insecure: true 或信任该证书）\n", *outCert, *outKey)
	return nil
}

func usage() {
	fmt.Fprint(os.Stderr, `xu — QUIC 加密隧道代理
用法:
  xu server -c configs/server.yaml    启动服务端 (Debian)
  xu client -c configs/client.yaml    启动客户端 (Windows, 本地 SOCKS5)
  xu gen-cert [-cert f -key f -host n] 生成自签证书
  xu version
PSK 可用环境变量 XU_PSK 覆盖配置文件。
`)
}
