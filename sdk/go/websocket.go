package agentbox

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 defines the handshake with SHA-1
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// This file is the transport of the two bidirectional calls (Shell and ExecuteCommandStream):
// the Connect protocol over WebSocket (Connect RFC 008) with the JSON codec.
//
// One WebSocket carries one call, on the path of the procedure, with the subprotocol
// "connectrpc.1+json". Every message is a text message whose first byte says what it is:
//
//	M  the request headers (client) or response headers (server): [["name","value",...],...]
//	B  one message of the call, as JSON
//	C  the client has no more messages
//	S  the end of the call: {"error":{"code":"...","message":"..."},"metadata":{...}}
//
// The access token travels in M, not on the handshake: this is the form a browser must use,
// and agentbox authenticates the call when M arrives, before anything of it runs.
//
// The WebSocket itself is a minimal RFC 6455 client on the standard library: text messages,
// fragments on the way in, ping and close. No extensions are offered.

const (
	wsSubprotocol = "connectrpc.1+json"
	wsGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	wsFin    = 0x80
	wsMasked = 0x80
)

var errNoUpgrade = errors.New("agentbox: the HTTP client cannot carry a WebSocket " +
	"(it needs HTTP/1.1 and no Client.Timeout; bound a call with its context instead)")

// wsConn is one WebSocket connection.
type wsConn struct {
	rwc io.ReadWriteCloser
	br  *bufio.Reader

	wmu    sync.Mutex
	closed bool
}

// dialWS opens a WebSocket to the procedure of a call.
func (c *Client) dialWS(ctx context.Context, service, method string) (*wsConn, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("agentbox: %w", err)
	}

	key := base64.StdEncoding.EncodeToString(nonce[:])

	// The http and https schemes dial what ws and wss name.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/agentbox.v1."+service+"/"+method, nil)
	if err != nil {
		return nil, fmt.Errorf("agentbox: %w", err)
	}

	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Protocol", wsSubprotocol)
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agentbox: %s/%s: %w", service, method, err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()

		return nil, errorFromResponse(resp.StatusCode, resp.Header, b)
	}

	sum := sha1.Sum([]byte(key + wsGUID)) //nolint:gosec // RFC 6455

	rwc, ok := resp.Body.(io.ReadWriteCloser)

	switch {
	case !ok:
		resp.Body.Close()

		return nil, errNoUpgrade
	case !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket"),
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]),
		resp.Header.Get("Sec-WebSocket-Protocol") != wsSubprotocol,
		resp.Header.Get("Sec-WebSocket-Extensions") != "":
		rwc.Close()

		return nil, fmt.Errorf("agentbox: %s/%s: the server did not accept the WebSocket as %s", service, method, wsSubprotocol)
	}

	return &wsConn{rwc: rwc, br: bufio.NewReader(rwc)}, nil
}

// write sends one frame. It is safe for concurrent use.
func (w *wsConn) write(op byte, payload []byte) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return fmt.Errorf("agentbox: %w", err)
	}

	frame := make([]byte, 0, 14+len(payload))
	frame = append(frame, wsFin|op)

	switch n := len(payload); {
	case n < 126:
		frame = append(frame, wsMasked|byte(n))
	case n <= 0xffff:
		frame = append(frame, wsMasked|126)
		frame = binary.BigEndian.AppendUint16(frame, uint16(n))
	default:
		frame = append(frame, wsMasked|127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(n))
	}

	frame = append(frame, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}

	w.wmu.Lock()
	defer w.wmu.Unlock()

	if w.closed {
		return io.ErrClosedPipe
	}

	if _, err := w.rwc.Write(frame); err != nil {
		return fmt.Errorf("agentbox: %w", err)
	}

	return nil
}

// read returns the next data message. It answers pings and reports a close frame, or the end
// of the connection, as io.EOF. Only one goroutine may read.
func (w *wsConn) read() ([]byte, error) {
	var message []byte

	for {
		var head [2]byte
		if _, err := io.ReadFull(w.br, head[:]); err != nil {
			return nil, io.EOF
		}

		op, fin := head[0]&0x0f, head[0]&wsFin != 0
		size := uint64(head[1] & 0x7f)

		switch size {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, io.EOF
			}

			size = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, io.EOF
			}

			size = binary.BigEndian.Uint64(ext[:])
		}

		// A server never masks, and no extension was negotiated.
		if head[1]&wsMasked != 0 || head[0]&0x70 != 0 || size+uint64(len(message)) > maxFrame {
			return nil, errors.New("agentbox: the server sent a WebSocket frame this client does not accept")
		}

		payload := make([]byte, size)
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return nil, io.EOF
		}

		switch op {
		case wsOpPing:
			_ = w.write(wsOpPong, payload)
		case wsOpPong:
		case wsOpClose:
			_ = w.write(wsOpClose, payload)

			return nil, io.EOF
		case wsOpText, wsOpBinary, wsOpContinuation:
			message = append(message, payload...)
			if fin {
				return message, nil
			}
		default:
			return nil, errors.New("agentbox: the server sent an unknown WebSocket frame")
		}
	}
}

// close ends the connection. It is safe to call more than once and unblocks a read.
func (w *wsConn) close() error {
	w.wmu.Lock()
	defer w.wmu.Unlock()

	if w.closed {
		return nil
	}

	w.closed = true

	return w.rwc.Close()
}

// wsCall is one bidirectional call. One goroutine may read (next) while others send.
type wsCall struct {
	ctx  context.Context //nolint:containedctx // the lifetime of the call
	conn *wsConn
	stop func() bool
	done bool
}

// call opens a bidirectional call and sends its first message. ctx bounds the whole call:
// cancelling it ends the call.
func (c *Client) call(ctx context.Context, service, method string, first any) (*wsCall, error) {
	auth, err := c.bearer(ctx)
	if err != nil {
		return nil, err
	}

	conn, err := c.dialWS(ctx, service, method)
	if err != nil {
		return nil, err
	}

	// The request context no longer governs an upgraded connection.
	w := &wsCall{ctx: ctx, conn: conn}
	w.stop = context.AfterFunc(ctx, func() { _ = conn.close() })

	headers, _ := json.Marshal([][]string{{"authorization", auth}})

	if err = conn.write(wsOpText, append([]byte{'M'}, headers...)); err == nil {
		err = w.send(first)
	}

	if err != nil {
		_ = w.close()

		return nil, err
	}

	return w, nil
}

// send sends one message of the call.
func (w *wsCall) send(msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("agentbox: encode message: %w", err)
	}

	return w.conn.write(wsOpText, append([]byte{'B'}, b...))
}

// closeSend tells the server that the client has no more messages.
func (w *wsCall) closeSend() error {
	return w.conn.write(wsOpText, []byte{'C'})
}

// next returns the next message of the server. At the end of the call it returns io.EOF, or
// the error the server ended the call with.
func (w *wsCall) next() ([]byte, error) {
	for {
		if w.done {
			return nil, io.EOF
		}

		data, err := w.conn.read()
		if err != nil || len(data) == 0 {
			w.done = true

			if cerr := w.ctx.Err(); cerr != nil {
				return nil, fmt.Errorf("agentbox: %w", cerr)
			}

			if err == nil || errors.Is(err, io.EOF) {
				return nil, errIncomplete(nil)
			}

			return nil, err
		}

		switch data[0] {
		case 'M':
		case 'B':
			return data[1:], nil
		case 'S':
			w.done = true
			_ = w.close()

			return nil, endOfStream(data[1:])
		default:
			w.done = true

			return nil, errors.New("agentbox: the server sent an unknown Connect message")
		}
	}
}

// close ends the call and releases the connection. It is safe to call more than once.
func (w *wsCall) close() error {
	w.stop()

	return w.conn.close()
}
