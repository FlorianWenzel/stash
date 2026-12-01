package main

// WebSocket, as much of it as a knob or a camera needs: the server's side
// of the opening handshake, and whole messages of modest size in both
// directions.

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	opText   = 1
	opBinary = 2
	opClose  = 8
	opPing   = 9
	opPong   = 10
	// The longest message a device may send: a camera's preview picture.
	maxIncoming = 64 << 10
)

type wsConn struct {
	conn   net.Conn
	reader *bufio.Reader
	write  sync.Mutex
}

// acceptKey is the answer to a client's Sec-WebSocket-Key.
func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// upgrade turns a request into a WebSocket connection. On failure it has
// answered the request itself.
func upgrade(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || key == "" {
		http.Error(w, "this address speaks WebSocket only", http.StatusBadRequest)
		return nil, errors.New("not a WebSocket request")
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "cannot take over the connection", http.StatusInternalServerError)
		return nil, errors.New("connection cannot be hijacked")
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	answer := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"
	if _, err := conn.Write([]byte(answer)); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, reader: buffered.Reader}, nil
}

// Read gives the next text or binary message. Pings are answered and pongs
// dropped on the way. It fails when the other side closes, is silent for
// longer than `patience`, or breaks the rules.
func (c *wsConn) Read(patience time.Duration) (op byte, payload []byte, err error) {
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(patience))
		var head [2]byte
		if _, err := io.ReadFull(c.reader, head[:]); err != nil {
			return 0, nil, err
		}
		final, op := head[0]&0x80 != 0, head[0]&0x0f
		masked, size := head[1]&0x80 != 0, uint64(head[1]&0x7f)
		switch size {
		case 126:
			var long [2]byte
			if _, err := io.ReadFull(c.reader, long[:]); err != nil {
				return 0, nil, err
			}
			size = uint64(binary.BigEndian.Uint16(long[:]))
		case 127:
			return 0, nil, errors.New("message too long")
		}
		// Clients must scramble what they send, and we take no messages in
		// several pieces: a device has no reason to send one.
		if !masked || !final || head[0]&0x70 != 0 || size > maxIncoming {
			return 0, nil, errors.New("frame not acceptable")
		}
		var mask [4]byte
		if _, err := io.ReadFull(c.reader, mask[:]); err != nil {
			return 0, nil, err
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(c.reader, payload); err != nil {
			return 0, nil, err
		}
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
		switch op {
		case opText, opBinary:
			return op, payload, nil
		case opPing:
			if len(payload) > 125 {
				return 0, nil, errors.New("ping too long")
			}
			if err := c.Write(opPong, payload); err != nil {
				return 0, nil, err
			}
		case opPong:
		case opClose:
			_ = c.Write(opClose, nil)
			return 0, nil, io.EOF
		default:
			return 0, nil, errors.New("unknown kind of frame")
		}
	}
}

// Write sends one whole message.
func (c *wsConn) Write(op byte, payload []byte) error {
	frame := make([]byte, 0, len(payload)+10)
	frame = append(frame, 0x80|op)
	switch {
	case len(payload) < 126:
		frame = append(frame, byte(len(payload)))
	case len(payload) < 65536:
		frame = append(frame, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		// The list of boxes of a very large household.
		frame = append(frame, 127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(len(payload)))
	}
	frame = append(frame, payload...)
	c.write.Lock()
	defer c.write.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
	_, err := c.conn.Write(frame)
	return err
}

func (c *wsConn) Close() { c.conn.Close() }
