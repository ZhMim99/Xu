// Package socks5 实现最小 SOCKS5 服务端入口（RFC 1928，CONNECT，无认证）。
// 仅监听回环地址供本机应用/FlClash 使用。
package socks5

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
)

const (
	ver5       = 5
	methodNone = 0x00
	cmdConnect = 0x01

	repOK              = 0x00
	repGeneralFailure  = 0x01
	repNotAllowed      = 0x02
	repNetUnreachable  = 0x03
	repHostUnreachable = 0x04
	repConnRefused     = 0x05
	repCmdUnsupported  = 0x07
	repAtypUnsupported = 0x08
)

// DialFunc 由上层提供：给定 "host:port" 返回已建立的隧道流。
type DialFunc func(addr string) (io.ReadWriteCloser, error)

// ServeConn 处理单条 SOCKS5 连接：握手→请求→经 DialFunc 建隧道→双向转发。
func ServeConn(c net.Conn, dial DialFunc) {
	defer c.Close()
	if err := handshake(c); err != nil {
		return
	}
	addr, err := readRequest(c)
	if err != nil {
		if errors.Is(err, errUnsupported) {
			writeReply(c, repCmdUnsupported)
		}
		return
	}
	remote, err := dial(addr)
	if err != nil {
		writeReply(c, repHostUnreachable)
		return
	}
	defer remote.Close()
	if err := writeReply(c, repOK); err != nil {
		return
	}
	pipe(c, remote)
}

var errUnsupported = errors.New("socks5: unsupported command")

func handshake(c net.Conn) error {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return err
	}
	if head[0] != ver5 || head[1] == 0 {
		return errors.New("socks5: bad greeting")
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return err
	}
	for _, m := range methods {
		if m == methodNone {
			_, err := c.Write([]byte{ver5, methodNone})
			return err
		}
	}
	c.Write([]byte{ver5, 0xFF})
	return errors.New("socks5: no acceptable method")
}

func readRequest(c net.Conn) (string, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		return "", err
	}
	if head[0] != ver5 {
		return "", errors.New("socks5: bad version")
	}
	if head[1] != cmdConnect {
		return "", errUnsupported
	}
	var host string
	switch head[3] {
	case 0x01:
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		host = net.IP(b).String()
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return "", err
		}
		b := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		host = string(b)
	case 0x04:
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		host = net.IP(b).String()
	default:
		writeReply(c, repAtypUnsupported)
		return "", fmt.Errorf("socks5: bad atyp %d", head[3])
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb)))), nil
}

func writeReply(c net.Conn, rep byte) error {
	// BND 固定 0.0.0.0:0（对 CONNECT 语义无影响）
	_, err := c.Write([]byte{ver5, rep, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	return err
}

// pipe 双向转发，任一侧写失败即整体关闭。
func pipe(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); a.Close(); b.Close(); done <- struct{}{} }()
	go func() { io.Copy(b, a); b.Close(); a.Close(); done <- struct{}{} }()
	<-done
	<-done
}

// Listen 启动 SOCKS5 监听循环。
func Listen(addr string, dial DialFunc) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go ServeConn(c, dial)
		}
	}()
	return ln, nil
}