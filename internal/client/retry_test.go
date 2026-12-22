package client

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"xu/internal/auth"
	"xu/internal/config"
	"xu/internal/proto"
	"xu/internal/transport"
)

func TestDialRetriesUnresponsiveSession(t *testing.T) {
	cert, err := transport.GenerateSelfSigned("xu")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := transport.Listen("127.0.0.1:0", transport.ServerTLS(cert, "auto"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const psk = "retry-test"
	var connections atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			n := connections.Add(1)
			go func() {
				defer conn.CloseWithError(0, "")
				first, err := conn.AcceptStream(ctx)
				if err != nil {
					return
				}
				first.SetDeadline(time.Now().Add(5 * time.Second))
				status, _ := auth.Verify(first, []byte(psk), 30*time.Second, auth.NewReplayCache(30*time.Second))
				first.Write([]byte{status})
				first.Close()
				var stalled atomic.Bool
				for {
					st, err := conn.AcceptStream(ctx)
					if err != nil {
						return
					}
					go func() {
						defer st.Close()
						st.SetDeadline(time.Now().Add(5 * time.Second))
						head := make([]byte, 2)
						if _, err := io.ReadFull(st, head); err != nil || head[0] != proto.Version {
							return
						}
						r := io.MultiReader(bytes.NewReader(head), st)
						switch head[1] {
						case proto.CmdMetrics:
							if _, err := proto.ReadMetrics(r); err == nil {
								_ = proto.WriteMetrics(st, proto.Metrics{Packets: 1})
							}
						case proto.CmdSwitch:
							if _, err := proto.ReadSwitch(r); err == nil {
								_ = proto.WriteSwitchAck(st)
							}
						default:
							if _, _, err := proto.ReadRequest(r); err != nil {
								return
							}
							if n == 1 && stalled.CompareAndSwap(false, true) {
								<-conn.Context().Done() // 首个会话故意永不响应 CONNECT
								return
							}
							if proto.WriteResponse(st, proto.StatusOK) != nil {
								return
							}
							st.SetDeadline(time.Time{})
							_, _ = io.Copy(st, st)
						}
					}()
				}
			}()
		}
	}()

	c := New(&config.Client{Server: ln.Addr().String(), PSK: psk, SNI: "xu", Insecure: true,
		AuthWindow: 30, CC: "auto", Transport: "auto"})
	c.handshakeTimeout = 500 * time.Millisecond
	st, err := c.dial(ctx, "example.invalid:443")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Write([]byte("recovered")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("recovered"))
	if _, err := io.ReadFull(st, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "recovered" || connections.Load() < 2 {
		t.Fatalf("echo=%q connections=%d", got, connections.Load())
	}
}
