package noodlewok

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
	"net/http"
	"strings"
	"sync"
	"time"
)

// A small RFC 6455 client, just enough for ComfyUI's /ws endpoint: text and binary messages, fragmentation,
// ping/pong and close. No extensions or subprotocols. The upgrade goes through the caller's *http.Client, so
// custom transports, proxies and TLS settings apply.

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA

	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// maxMessageSize caps one websocket message. Preview images are small; this only stops a broken peer from
// making us allocate without bound.
var maxMessageSize int64 = 64 << 20

// ErrWebSocketUnsupported is returned by [Client.Events] when the server (or a proxy in front of it) did not
// accept the websocket upgrade. [Client.Run] falls back to polling in that case.
var ErrWebSocketUnsupported = errors.New("noodlewok: server did not accept the websocket upgrade")

type wsConn struct {
	rwc io.ReadWriteCloser
	br  *bufio.Reader

	wmu    sync.Mutex
	closed bool

	closeOnce sync.Once
}

// dialWS upgrades req (an http or https GET) to a websocket. The context only bounds the handshake.
func dialWS(ctx context.Context, hc *http.Client, req *http.Request) (*wsConn, error) {
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	req = req.Clone(ctx)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")

	// Don't follow redirects for the upgrade; a redirect means this isn't the websocket endpoint.
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// A client-wide Timeout would also cut the socket off later, so it doesn't apply here; ctx bounds the dial.
	c.Timeout = 0

	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body.Close()
		return nil, fmt.Errorf("%w (HTTP %d)", ErrWebSocketUnsupported, resp.StatusCode)
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		resp.Body.Close()
		return nil, fmt.Errorf("%w (transport gave no writable body)", ErrWebSocketUnsupported)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") || resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		rwc.Close()
		return nil, fmt.Errorf("%w (bad handshake response)", ErrWebSocketUnsupported)
	}
	return &wsConn{rwc: rwc, br: bufio.NewReader(rwc)}, nil
}

func acceptKey(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// readMessage returns the next complete text or binary message. Pings are answered and pongs dropped on the way.
// A close frame from the server ends the stream with io.EOF.
func (c *wsConn) readMessage() (op byte, payload []byte, err error) {
	var msgOp byte
	var buf []byte
	for {
		fin, op, data, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case opPing:
			if err := c.writeFrame(opPong, data); err != nil {
				return 0, nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			code := []byte{}
			if len(data) >= 2 {
				code = data[:2]
			}
			c.closeWith(code)
			return 0, nil, io.EOF
		case opText, opBinary:
			if msgOp != 0 {
				return 0, nil, errors.New("noodlewok: websocket protocol error: new message inside a fragmented one")
			}
			msgOp = op
			buf = data
		case opContinuation:
			if msgOp == 0 {
				return 0, nil, errors.New("noodlewok: websocket protocol error: continuation without a message")
			}
			if int64(len(buf))+int64(len(data)) > maxMessageSize {
				return 0, nil, errors.New("noodlewok: websocket message too large")
			}
			buf = append(buf, data...)
		default:
			return 0, nil, fmt.Errorf("noodlewok: websocket protocol error: opcode %d", op)
		}
		if fin {
			return msgOp, buf, nil
		}
	}
}

func (c *wsConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(c.br, h[:]); err != nil {
		return
	}
	fin = h[0]&0x80 != 0
	if h[0]&0x70 != 0 {
		err = errors.New("noodlewok: websocket protocol error: reserved bits set")
		return
	}
	op = h[0] & 0x0F
	masked := h[1]&0x80 != 0
	n := int64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		n = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		u := binary.BigEndian.Uint64(b[:])
		if u > uint64(maxMessageSize) {
			err = errors.New("noodlewok: websocket message too large")
			return
		}
		n = int64(u)
	}
	if op >= opClose && (n > 125 || !fin) {
		err = errors.New("noodlewok: websocket protocol error: bad control frame")
		return
	}
	if n > maxMessageSize {
		err = errors.New("noodlewok: websocket message too large")
		return
	}
	var mask [4]byte
	if masked {
		// RFC 6455 says a client should fail on a masked server frame; this one tolerates it.
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return
}

// writeFrame sends one masked frame. Safe for concurrent use.
func (c *wsConn) writeFrame(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return errors.New("noodlewok: websocket closed")
	}
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|op)
	n := len(payload)
	switch {
	case n <= 125:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	frame := make([]byte, len(hdr)+n)
	copy(frame, hdr)
	for i, b := range payload {
		frame[len(hdr)+i] = b ^ mask[i%4]
	}
	_, err := c.rwc.Write(frame)
	return err
}

// Close sends a normal close frame (best effort) and closes the connection.
func (c *wsConn) Close() error { return c.closeWith([]byte{0x03, 0xE8}) }

func (c *wsConn) closeWith(payload []byte) error {
	var err error
	c.closeOnce.Do(func() {
		// The close frame is best effort. A peer that stopped reading could block the write, so it gets a
		// second at most and the connection is closed either way.
		done := make(chan struct{})
		go func() {
			_ = c.writeFrame(opClose, payload)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		err = c.rwc.Close()
		c.wmu.Lock()
		c.closed = true
		c.wmu.Unlock()
	})
	return err
}

// pingLoop sends a ping every interval until stop is closed or a write fails, which keeps idle proxies from
// dropping the socket during long renders.
func (c *wsConn) pingLoop(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := c.writeFrame(opPing, nil); err != nil {
				// A dead link: close it so a blocked read returns instead of waiting on TCP keepalive.
				c.rwc.Close()
				return
			}
		}
	}
}
