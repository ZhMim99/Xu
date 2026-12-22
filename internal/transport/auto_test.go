package transport

import (
	"context"
	"crypto/tls"
	"io"
	"testing"
	"time"

	"github.com/sagernet/quic-go"
)

func TestAutoSamePortQUICAndFEC(t *testing.T) {
	cert, err := GenerateSelfSigned("xu")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := ListenAuto("127.0.0.1:0", ServerTLS(cert, "auto"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go ln.Serve(ctx, serveEcho, serveEcho)
	for _, test := range []struct {
		name string
		fec  bool
		dial func(context.Context, string, *tls.Config) (*quic.Conn, error)
	}{{"quic", false, Dial}, {"udpfec", true, DialFEC}} {
		t.Run(test.name, func(t *testing.T) {
			conn, err := test.dial(ctx, ln.Addr().String(), ClientTLS("xu", true, "auto"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseWithError(0, "")
			if !NegotiatedAuto(conn) {
				t.Fatal("auto ALPN not negotiated")
			}
			st, err := conn.OpenStreamSync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			payload := []byte(test.name + " same UDP port")
			if _, err := st.Write(payload); err != nil {
				t.Fatal(err)
			}
			st.Close()
			got, err := io.ReadAll(st)
			if err != nil || string(got) != string(payload) {
				t.Fatalf("echo=%q err=%v", got, err)
			}
		})
	}
}

func serveEcho(ctx context.Context, ln *quic.Listener) error {
	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			return err
		}
		go func() {
			defer conn.CloseWithError(0, "")
			for {
				st, err := conn.AcceptStream(ctx)
				if err != nil {
					return
				}
				go func() {
					io.Copy(st, st)
					st.Close()
				}()
			}
		}()
	}
}
