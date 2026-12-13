// ws.go 是一个只够驱动本地 CDP 的最小 WebSocket 客户端（RFC 6455）。
//
// 为什么不引依赖：仓库现在零 WebSocket 依赖，只为「本机 127.0.0.1 上一个
// CDP 通道」引一个第三方库不划算。CDP 只用 text 帧、不分片、payload 由我们
// 自己控制大小，所以这里只实现握手 + 文本帧 + ping/pong + close，够用且可测。
package clientclaim

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type wsConn struct {
	c   net.Conn
	br  *bufio.Reader
	wmu sync.Mutex
}

// wsDial 完成 HTTP Upgrade 握手。
func wsDial(rawURL string, timeout time.Duration) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("解析 CDP 地址失败: %w", err)
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("只支持 ws:// 地址，实际 %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	conn, err := net.DialTimeout("tcp", host, timeout)
	if err != nil {
		return nil, fmt.Errorf("连接 CDP 失败: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		conn.Close()
		return nil, err
	}
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("CDP 握手发送失败: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("CDP 握手读取失败: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("CDP 握手被拒: HTTP %d", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{c: conn, br: br}, nil
}

func (w *wsConn) Close() error { return w.c.Close() }

// WriteText 写一个客户端文本帧（客户端发出的帧必须掩码）。
func (w *wsConn) WriteText(payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	n := len(payload)
	buf := make([]byte, 0, n+14)
	buf = append(buf, 0x81) // FIN + text
	switch {
	case n < 126:
		buf = append(buf, byte(n)|0x80)
	case n <= 0xFFFF:
		buf = append(buf, 126|0x80, byte(n>>8), byte(n))
	default:
		buf = append(buf, 127|0x80)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		buf = append(buf, l[:]...)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	buf = append(buf, mask[:]...)
	for i, b := range payload {
		buf = append(buf, b^mask[i%4])
	}
	_ = w.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := w.c.Write(buf)
	return err
}

// ReadText 读一条完整文本消息，自动回 pong、跳过 pong、遇 close 返回 io.EOF。
func (w *wsConn) ReadText(deadline time.Time) ([]byte, error) {
	_ = w.c.SetReadDeadline(deadline)
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.br, h[:]); err != nil {
			return nil, err
		}
		fin := h[0]&0x80 != 0
		op := h[0] & 0x0F
		masked := h[1]&0x80 != 0
		ln := int64(h[1] & 0x7F)
		switch ln {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(w.br, b[:]); err != nil {
				return nil, err
			}
			ln = int64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(w.br, b[:]); err != nil {
				return nil, err
			}
			ln = int64(binary.BigEndian.Uint64(b[:]))
		}
		if ln < 0 || ln > 64<<20 {
			return nil, errors.New("CDP 帧过大")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, ln)
		if ln > 0 {
			if _, err := io.ReadFull(w.br, data); err != nil {
				return nil, err
			}
		}
		if masked {
			for i := range data {
				data[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			if err := w.writeFrame(0xA, data); err != nil {
				return nil, err
			}
			continue
		case 0xA:
			continue
		case 0x0, 0x1, 0x2:
			msg = append(msg, data...)
		default:
			continue
		}
		if fin {
			return msg, nil
		}
	}
}

func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	buf := []byte{0x80 | opcode}
	n := len(payload)
	if n < 126 {
		buf = append(buf, byte(n)|0x80)
	} else {
		buf = append(buf, 126|0x80, byte(n>>8), byte(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	buf = append(buf, mask[:]...)
	for i, b := range payload {
		buf = append(buf, b^mask[i%4])
	}
	_, err := w.c.Write(buf)
	return err
}
