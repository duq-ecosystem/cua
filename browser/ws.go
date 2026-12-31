package browser

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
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
)

const (
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxFrameBytes = 64 << 20

	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA
)

// wsConn is a minimal RFC 6455 WebSocket connection supporting text and control frames.
type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	bw        *bufio.Writer
	isClient  bool
	writeMu   sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

func acceptWS(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("browser: missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "unsupported websocket version", http.StatusBadRequest)
		return nil, errors.New("browser: unsupported websocket version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("browser: missing Sec-WebSocket-Key")
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return nil, errors.New("browser: response writer does not support hijacking")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, fmt.Errorf("browser: hijack websocket connection: %w", err)
	}

	accept := computeWSAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := brw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("browser: write websocket handshake: %w", err)
	}
	if err := brw.Flush(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("browser: flush websocket handshake: %w", err)
	}
	return &wsConn{
		conn:     conn,
		br:       brw.Reader,
		bw:       brw.Writer,
		isClient: false,
	}, nil
}

func dialWS(ctx context.Context, rawURL string, headers http.Header) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("browser: parse ws url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "ws") {
		return nil, fmt.Errorf("browser: unsupported ws scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}

	var reqBuf strings.Builder
	reqBuf.WriteString("GET " + reqURI + " HTTP/1.1\r\n")
	reqBuf.WriteString("Host: " + u.Host + "\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
	for k, vals := range headers {
		for _, v := range vals {
			reqBuf.WriteString(k + ": " + v + "\r\n")
		}
	}
	reqBuf.WriteString("\r\n")

	bw := bufio.NewWriter(conn)
	if _, err := bw.WriteString(reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("browser: websocket dial HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != computeWSAccept(key) {
		_ = conn.Close()
		return nil, errors.New("browser: invalid Sec-WebSocket-Accept")
	}

	return &wsConn{
		conn:     conn,
		br:       br,
		bw:       bw,
		isClient: true,
	}, nil
}

func computeWSAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerContainsToken(h http.Header, name, wantLower string) bool {
	for _, v := range h.Values(name) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.ToLower(strings.TrimSpace(part)) == wantLower {
				return true
			}
		}
	}
	return false
}

func (c *wsConn) ReadText() ([]byte, error) {
	var assembled []byte
	inFragment := false

	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}

		switch op {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
		case wsOpPong:
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, nil)
			return nil, io.EOF
		case wsOpText:
			if inFragment {
				return nil, errors.New("browser: unexpected new text frame during fragmented message")
			}
			if fin {
				return payload, nil
			}
			inFragment = true
			assembled = append(assembled[:0], payload...)
		case wsOpContinuation:
			if !inFragment {
				return nil, errors.New("browser: unexpected continuation frame")
			}
			if len(assembled)+len(payload) > wsMaxFrameBytes {
				return nil, errors.New("browser: websocket message exceeds size limit")
			}
			assembled = append(assembled, payload...)
			if fin {
				return assembled, nil
			}
		case wsOpBinary:
			return nil, errors.New("browser: unexpected binary websocket frame")
		default:
			return nil, fmt.Errorf("browser: unsupported websocket opcode %d", op)
		}
	}
}

func (c *wsConn) WriteText(data []byte) error {
	return c.writeFrame(wsOpText, data)
}

func (c *wsConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	op = hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if length > wsMaxFrameBytes {
		return false, 0, nil, fmt.Errorf("browser: websocket frame length %d exceeds limit", length)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload = make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
		}
	}
	return fin, op, payload, nil
}

func (c *wsConn) writeFrame(op byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [14]byte
	hdr[0] = 0x80 | (op & 0x0f)
	maskBit := byte(0)
	if c.isClient {
		maskBit = 0x80
	}

	n := len(payload)
	hdrLen := 2
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	var maskKey [4]byte
	if c.isClient {
		_, _ = rand.Read(maskKey[:])
		copy(hdr[hdrLen:hdrLen+4], maskKey[:])
		hdrLen += 4
	}

	if _, err := c.bw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if c.isClient {
			masked := make([]byte, n)
			for i, b := range payload {
				masked[i] = b ^ maskKey[i&3]
			}
			if _, err := c.bw.Write(masked); err != nil {
				return err
			}
		} else {
			if _, err := c.bw.Write(payload); err != nil {
				return err
			}
		}
	}
	return c.bw.Flush()
}

func (c *wsConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}
