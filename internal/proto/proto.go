// Package proto 定义 xu 隧道内每条 QUIC stream 上的请求/响应线格式。
// 请求: [1]version [1]cmd [1]atyp [addr...] [2]port(BE)
// 响应: [1]version [1]status
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
)

const (
	Version    byte = 1
	CmdConnect byte = 1

	AtypIPv4   byte = 1
	AtypDomain byte = 3
	AtypIPv6   byte = 4

	StatusOK               byte = 0
	StatusGeneralFailure   byte = 1
	StatusConnRefused      byte = 5
	StatusCmdNotSupported  byte = 7
	StatusAtypNotSupported byte = 8

	maxDomainLen = 255
)

var ErrBadVersion = errors.New("proto: unsupported version")

// WriteRequest 将 "host:port" 目标写入流。host 可为 IPv4/IPv6/域名。
func WriteRequest(w io.Writer, cmd byte, addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("proto: invalid addr %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("proto: invalid port %q", portStr)
	}
	buf := make([]byte, 0, 3+1+255+2)
	buf = append(buf, Version, cmd)
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			buf = append(buf, AtypIPv4)
			buf = append(buf, v4...)
		} else {
			buf = append(buf, AtypIPv6)
			buf = append(buf, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > maxDomainLen {
			return fmt.Errorf("proto: invalid domain length %d", len(host))
		}
		buf = append(buf, AtypDomain, byte(len(host)))
		buf = append(buf, host...)
	}
	buf = binary.BigEndian.AppendUint16(buf, uint16(port))
	_, err = w.Write(buf)
	return err
}

// ReadRequest 从流中读取请求，返回 cmd 与规范化 "host:port"。
func ReadRequest(r io.Reader) (cmd byte, addr string, err error) {
	head := make([]byte, 3)
	if _, err = io.ReadFull(r, head); err != nil {
		return 0, "", err
	}
	if head[0] != Version {
		return 0, "", ErrBadVersion
	}
	cmd = head[1]
	var host string
	switch head[2] {
	case AtypIPv4:
		b := make([]byte, 4)
		if _, err = io.ReadFull(r, b); err != nil {
			return 0, "", err
		}
		host = net.IP(b).String()
	case AtypIPv6:
		b := make([]byte, 16)
		if _, err = io.ReadFull(r, b); err != nil {
			return 0, "", err
		}
		host = net.IP(b).String()
	case AtypDomain:
		l := make([]byte, 1)
		if _, err = io.ReadFull(r, l); err != nil {
			return 0, "", err
		}
		if l[0] == 0 {
			return 0, "", errors.New("proto: empty domain")
		}
		b := make([]byte, int(l[0]))
		if _, err = io.ReadFull(r, b); err != nil {
			return 0, "", err
		}
		host = string(b)
	default:
		return 0, "", fmt.Errorf("proto: unsupported atyp %d", head[2])
	}
	pb := make([]byte, 2)
	if _, err = io.ReadFull(r, pb); err != nil {
		return 0, "", err
	}
	port := binary.BigEndian.Uint16(pb)
	if port == 0 {
		return 0, "", errors.New("proto: zero port")
	}
	return cmd, net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}

func WriteResponse(w io.Writer, status byte) error {
	_, err := w.Write([]byte{Version, status})
	return err
}

func ReadResponse(r io.Reader) (byte, error) {
	b := make([]byte, 2)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, err
	}
	if b[0] != Version {
		return 0, ErrBadVersion
	}
	return b[1], nil
}