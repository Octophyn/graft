// Package ws is a small, dependency-free WebSocket (RFC 6455) implementation:
// the server handshake, message framing with fragmentation, ping/pong
// keepalive, the close handshake, message size limits and UTF-8 validation of
// text messages, plus a minimal client.
//
// Applications use the typed layer in package web (web.WebSocket), which adds
// Graft's binding, validation, authentication and docs. This package is the
// protocol underneath, for libraries and tests.
//
// Not implemented: extensions (permessage-deflate), which are never negotiated,
// so every connection is interoperable without them.
//
// Conformance: both Accept and Dial pass the Autobahn testsuite (make
// autobahn): 301 cases excluding the compression ones, none failed. Two cases
// (6.4.3, 6.4.4) are "non-strict": invalid UTF-8 inside one frame is detected
// when the frame has been read, not while its bytes are still arriving;
// invalid UTF-8 across the frames of a fragmented message fails fast.
package ws

import (
	"bufio"
	"bytes"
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
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// MessageType is the kind of a data message.
type MessageType int

// The kinds of data message.
const (
	Text   MessageType = 1
	Binary MessageType = 2
)

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// Close status codes (RFC 6455 section 7.4.1).
const (
	CloseNormal          = 1000
	CloseGoingAway       = 1001
	CloseProtocolError   = 1002
	CloseUnsupportedData = 1003
	CloseNoStatus        = 1005 // never sent: reported when the peer sent no code
	CloseAbnormal        = 1006 // never sent: the connection dropped
	CloseInvalidPayload  = 1007
	ClosePolicyViolation = 1008
	CloseMessageTooBig   = 1009
	CloseInternalError   = 1011
)

// CloseError is returned by reads when the peer closes the connection. A
// normal close has code 1000 (or 1001 for a client navigating away).
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("websocket closed: %d", e.Code)
	}
	return fmt.Sprintf("websocket closed: %d %s", e.Code, e.Reason)
}

// IsNormalClose reports whether err is a close that is not a failure.
func IsNormalClose(err error) bool {
	var ce *CloseError
	return errors.As(err, &ce) && (ce.Code == CloseNormal || ce.Code == CloseGoingAway || ce.Code == CloseNoStatus)
}

// ErrClosed is returned for operations on a connection that has been closed.
var ErrClosed = errors.New("websocket: connection closed")

// Options configure a connection.
type Options struct {
	// MaxMessageBytes limits one message (default 1 MiB). A bigger message
	// closes the connection with 1009.
	MaxMessageBytes int64
	// PingInterval is how often the server pings an idle client (default 30s;
	// negative disables keepalive). A client that answers nothing for
	// PingInterval + PongWait is considered gone.
	PingInterval time.Duration
	// PongWait is how long after a ping an answer may take (default 20s).
	PongWait time.Duration
	// WriteTimeout bounds each write (default 10s), so a stalled client cannot
	// hold the connection's goroutine forever.
	WriteTimeout time.Duration
}

func (o *Options) defaults() {
	if o.MaxMessageBytes <= 0 {
		o.MaxMessageBytes = 1 << 20
	}
	if o.PingInterval == 0 {
		o.PingInterval = 30 * time.Second
	}
	if o.PongWait <= 0 {
		o.PongWait = 20 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 10 * time.Second
	}
}

// Conn is one WebSocket connection. Reads must come from a single goroutine;
// writes (WriteMessage, Ping, Close) are safe from any goroutine.
type Conn struct {
	nc       net.Conn
	br       *bufio.Reader
	isClient bool
	opt      Options
	sub      string

	wmu sync.Mutex // serialises frame writes

	mu          sync.Mutex
	closeSent   bool
	closed      bool
	closeRecv   *CloseError
	done        chan struct{}
	pingStop    chan struct{}
	pingStopped sync.Once
}

// Subprotocol is the negotiated subprotocol ("" if none).
func (c *Conn) Subprotocol() string { return c.sub }

// RemoteAddr is the peer's address.
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }

// ---- handshake: server

// AcceptOptions configure Accept.
type AcceptOptions struct {
	Options
	// Origins lists allowed Origin values ("https://app.example.com"; "*" allows
	// any). By default a browser's Origin must match the request's Host, which
	// blocks cross-site WebSocket hijacking. Requests without an Origin header
	// (non-browser clients) are always allowed.
	Origins []string
	// Subprotocols lists the application's subprotocols, in preference order.
	// The first one the client offered is selected.
	Subprotocols []string
}

// HandshakeError is a failed upgrade; Status is the HTTP status to answer with.
type HandshakeError struct {
	Status int
	Msg    string
}

func (e *HandshakeError) Error() string { return "websocket handshake: " + e.Msg }

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + guid))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func originAllowed(r *http.Request, allowed []string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	for _, a := range allowed {
		if a == "*" || strings.EqualFold(a, origin) {
			return true
		}
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// Accept validates the upgrade request, takes over the connection and returns
// it. On failure it writes nothing and returns a *HandshakeError, so the
// caller can answer with its normal error response.
func Accept(w http.ResponseWriter, r *http.Request, opts AcceptOptions) (*Conn, error) {
	opts.defaults()
	switch {
	case r.Method != http.MethodGet:
		return nil, &HandshakeError{http.StatusMethodNotAllowed, "the upgrade request must be a GET"}
	case !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket"):
		return nil, &HandshakeError{http.StatusBadRequest, "this endpoint speaks WebSocket: send Connection: Upgrade and Upgrade: websocket"}
	case r.Header.Get("Sec-WebSocket-Version") != "13":
		w.Header().Set("Sec-WebSocket-Version", "13")
		return nil, &HandshakeError{http.StatusUpgradeRequired, "unsupported WebSocket version (13 is supported)"}
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 16 {
		return nil, &HandshakeError{http.StatusBadRequest, "missing or malformed Sec-WebSocket-Key"}
	}
	if !originAllowed(r, opts.Origins) {
		return nil, &HandshakeError{http.StatusForbidden, "origin not allowed"}
	}
	var sub string
	for _, offered := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, o := range strings.Split(offered, ",") {
			o = strings.TrimSpace(o)
			for _, mine := range opts.Subprotocols {
				if sub == "" && o == mine {
					sub = mine
				}
			}
		}
	}
	nc, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, &HandshakeError{http.StatusInternalServerError, "the connection cannot be taken over (HTTP/2 or a response wrapper without hijacking): " + err.Error()}
	}
	_ = nc.SetDeadline(time.Time{}) // the HTTP server's deadlines no longer apply

	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acceptKey(key) + "\r\n"
	if sub != "" {
		resp += "Sec-WebSocket-Protocol: " + sub + "\r\n"
	}
	resp += "\r\n"
	_ = nc.SetWriteDeadline(time.Now().Add(opts.WriteTimeout))
	if _, err := io.WriteString(nc, resp); err != nil {
		nc.Close()
		return nil, &HandshakeError{http.StatusInternalServerError, "writing the handshake: " + err.Error()}
	}
	_ = nc.SetWriteDeadline(time.Time{})
	// Read from the raw connection, not from the reader Hijack returns: that one
	// goes through the HTTP server's connection reader, which cancels the
	// request context on any read error, our own deadlines included. Only the
	// bytes it has already buffered (the client may send frames right behind the
	// handshake) are carried over.
	pre, _ := brw.Reader.Peek(brw.Reader.Buffered())
	br := bufio.NewReader(io.MultiReader(bytes.NewReader(append([]byte(nil), pre...)), nc))
	return newConn(nc, br, false, opts.Options, sub), nil
}

func newConn(nc net.Conn, br *bufio.Reader, client bool, opt Options, sub string) *Conn {
	c := &Conn{nc: nc, br: br, isClient: client, opt: opt, sub: sub, done: make(chan struct{}), pingStop: make(chan struct{})}
	if !client && opt.PingInterval > 0 {
		go c.keepalive()
	}
	return c
}

func (c *Conn) keepalive() {
	t := time.NewTicker(c.opt.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.pingStop:
			return
		case <-c.done:
			return
		case <-t.C:
			if err := c.Ping(nil); err != nil {
				return
			}
		}
	}
}

// ---- handshake: client

// DialOptions configure Dial.
type DialOptions struct {
	Options
	Header       http.Header // extra request headers (Authorization, Origin, Cookie...)
	Subprotocols []string
}

// Dial connects to a ws:// or wss:// (or http:// / https://) URL. wss uses the
// system's root certificates.
func Dial(ctx context.Context, rawURL string, opts DialOptions) (*Conn, *http.Response, error) {
	opts.defaults()
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	secure := u.Scheme == "wss" || u.Scheme == "https"
	host := u.Host
	if u.Port() == "" {
		if secure {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	d := net.Dialer{}
	nc, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, nil, fmt.Errorf("websocket: connecting to %s: %w", host, err)
	}
	if secure {
		nc, err = tlsClient(ctx, nc, u.Hostname())
		if err != nil {
			return nil, nil, fmt.Errorf("websocket: TLS handshake with %s: %w", host, err)
		}
	}
	var kb [16]byte
	_, _ = rand.Read(kb[:])
	key := base64.StdEncoding.EncodeToString(kb[:])
	path := u.RequestURI()
	req := "GET " + path + " HTTP/1.1\r\nHost: " + u.Host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + "\r\n"
	if len(opts.Subprotocols) > 0 {
		req += "Sec-WebSocket-Protocol: " + strings.Join(opts.Subprotocols, ", ") + "\r\n"
	}
	for k, vs := range opts.Header {
		for _, v := range vs {
			if strings.ContainsAny(k, "\r\n: ") || strings.ContainsAny(v, "\r\n") {
				nc.Close()
				return nil, nil, fmt.Errorf("websocket: header %q has a value that would break the request", k)
			}
			req += k + ": " + v + "\r\n"
		}
	}
	req += "\r\n"
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	}
	// A context cancelled without a deadline must interrupt the handshake too.
	stop := context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Now()) })
	defer stop()
	if _, err := io.WriteString(nc, req); err != nil {
		nc.Close()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		nc.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		// Connected, request sent, no answer: the server (or a proxy) accepted
		// the TCP connection but did not answer the upgrade in time.
		return nil, nil, fmt.Errorf("websocket: waiting for the upgrade response from %s: %w", host, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || !headerHasToken(resp.Header, "Upgrade", "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		nc.Close()
		return nil, resp, fmt.Errorf("websocket: the server answered %s instead of switching protocols", resp.Status)
	}
	if !stop() { // the context ended just now: the deadline it set must not leak into the session
		nc.Close()
		return nil, nil, ctx.Err()
	}
	_ = nc.SetDeadline(time.Time{})
	return newConn(nc, br, true, opts.Options, resp.Header.Get("Sec-WebSocket-Protocol")), resp, nil
}

// ---- writing

func (c *Conn) writeFrame(ctx context.Context, op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return ErrClosed
	}
	var hdr [14]byte
	hdr[0] = 0x80 | op // FIN: messages are written unfragmented
	n := 2
	maskBit := byte(0)
	if c.isClient {
		maskBit = 0x80
	}
	switch l := len(payload); {
	case l <= 125:
		hdr[1] = maskBit | byte(l)
	case l <= 0xFFFF:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:], uint16(l))
		n = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(l))
		n = 10
	}
	data := payload
	if c.isClient {
		var mk [4]byte
		_, _ = rand.Read(mk[:])
		copy(hdr[n:], mk[:])
		n += 4
		data = make([]byte, len(payload))
		for i := range payload {
			data[i] = payload[i] ^ mk[i%4]
		}
	}
	deadline := time.Now().Add(c.opt.WriteTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = c.nc.SetWriteDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = c.nc.SetWriteDeadline(time.Now()) })
	defer stop()
	if _, err := c.nc.Write(hdr[:n]); err != nil {
		return c.writeErr(ctx, err)
	}
	if len(data) > 0 {
		if _, err := c.nc.Write(data); err != nil {
			return c.writeErr(ctx, err)
		}
	}
	return nil
}

func (c *Conn) writeErr(ctx context.Context, err error) error {
	// A partial frame leaves the stream unusable: the connection is finished.
	c.CloseNow()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// WriteMessage sends one message. A Text message must be valid UTF-8.
func (c *Conn) WriteMessage(ctx context.Context, t MessageType, data []byte) error {
	switch t {
	case Text:
		if !utf8.Valid(data) {
			return errors.New("websocket: a text message must be valid UTF-8")
		}
		return c.writeFrame(ctx, opText, data)
	case Binary:
		return c.writeFrame(ctx, opBinary, data)
	}
	return fmt.Errorf("websocket: unknown message type %d", t)
}

// Ping sends a ping (payload up to 125 bytes). The peer's pong resets the
// idle timer; there is no per-ping callback.
func (c *Conn) Ping(payload []byte) error {
	if len(payload) > 125 {
		return errors.New("websocket: a ping payload is at most 125 bytes")
	}
	return c.writeFrame(context.Background(), opPing, payload)
}

// Close sends a close frame with the status code and reason, waits briefly for
// the peer's close, and closes the connection. Reason is cut to 123 bytes.
func (c *Conn) Close(code int, reason string) error {
	c.mu.Lock()
	if c.closeSent {
		c.mu.Unlock()
		return nil
	}
	c.closeSent = true
	c.mu.Unlock()
	if len(reason) > 123 {
		reason = strings.ToValidUTF8(reason[:123], "")
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload, uint16(code))
	copy(payload[2:], reason)
	err := c.writeFrame(context.Background(), opClose, payload)
	// Give the peer a moment to answer with its own close, then end the TCP connection.
	c.pingStopped.Do(func() { close(c.pingStop) })
	go func() {
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
		}
		c.CloseNow()
	}()
	return err
}

// CloseNow closes the transport without a close handshake.
func (c *Conn) CloseNow() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	close(c.done)
	c.mu.Unlock()
	c.pingStopped.Do(func() { close(c.pingStop) })
	_ = c.nc.Close()
}

// Done is closed when the connection is closed.
func (c *Conn) Done() <-chan struct{} { return c.done }

// ---- reading

func (c *Conn) fail(code int, reason string) error {
	_ = c.Close(code, reason)
	return &CloseError{Code: code, Reason: reason}
}

type frame struct {
	fin     bool
	op      byte
	payload []byte
}

func (c *Conn) readFrame() (frame, error) {
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return frame{}, err
	}
	f := frame{fin: h[0]&0x80 != 0, op: h[0] & 0x0F}
	if h[0]&0x70 != 0 {
		return f, c.fail(CloseProtocolError, "reserved bits set (no extension was negotiated)")
	}
	masked := h[1]&0x80 != 0
	if masked == c.isClient { // clients must mask, servers must not
		return f, c.fail(CloseProtocolError, "frames from a client must be masked and frames from a server must not")
	}
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return f, err
		}
		length = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return f, err
		}
		length = binary.BigEndian.Uint64(b[:])
		if length>>63 != 0 {
			return f, c.fail(CloseProtocolError, "invalid frame length")
		}
	}
	if f.op >= 0x8 && (length > 125 || !f.fin) {
		return f, c.fail(CloseProtocolError, "control frames must be short and unfragmented")
	}
	if int64(length) > c.opt.MaxMessageBytes {
		return f, c.fail(CloseMessageTooBig, fmt.Sprintf("message exceeds %d bytes", c.opt.MaxMessageBytes))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return f, err
		}
	}
	payload, err := readPayload(c.br, length)
	if err != nil {
		return f, err
	}
	f.payload = payload
	if masked {
		for i := range f.payload {
			f.payload[i] ^= mask[i%4]
		}
	}
	return f, nil
}

// readPayload reads n bytes, growing its buffer as they arrive instead of
// reserving n up front: a frame header can claim megabytes that never follow, and
// allocating for the claim would let one idle connection hold that much memory.
func readPayload(r io.Reader, n uint64) ([]byte, error) {
	const eager = 64 << 10 // small frames are read into an exact buffer
	if n <= eager {
		buf := make([]byte, n)
		_, err := io.ReadFull(r, buf)
		return buf, err
	}
	var buf bytes.Buffer
	buf.Grow(eager)
	if _, err := io.CopyN(&buf, r, int64(n)); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return buf.Bytes(), nil
}

// ReadMessage returns the next data message, answering pings and handling the
// close handshake on the way. A peer's close is returned as *CloseError (see
// IsNormalClose); a connection that drops is io.ErrUnexpectedEOF or a network
// error. It returns ctx.Err() if ctx ends first, which also closes the
// connection (a read cut short cannot be resumed).
func (c *Conn) ReadMessage(ctx context.Context) (MessageType, []byte, error) {
	// interrupted records that the caller's context (not the peer or the
	// network) cut this read short: only then is the context's error the cause.
	// The read deadline is set to the context's own, so the socket can time out a
	// moment before the context's callback runs; the deadline itself is checked too.
	ctxDeadline, hasDeadline := ctx.Deadline()
	var cancelled atomic.Bool
	stop := context.AfterFunc(ctx, func() { cancelled.Store(true); _ = c.nc.SetReadDeadline(time.Now()) })
	defer stop()
	interrupted := func() bool {
		return cancelled.Load() || ctx.Err() != nil || (hasDeadline && !time.Now().Before(ctxDeadline))
	}
	var (
		msg     []byte
		msgOp   byte
		inMsg   bool
		checked int // msg[:checked] is whole, valid UTF-8 runes (text messages)
		finish  = func(err error) (MessageType, []byte, error) {
			if interrupted() && !errors.As(err, new(*CloseError)) {
				c.CloseNow()
				// The socket times out at the context's deadline, which can be a
				// moment before the context itself expires: ctx.Err() may still be
				// nil, and a nil error here would be a successful empty read.
				if cerr := ctx.Err(); cerr != nil {
					return 0, nil, cerr
				}
				return 0, nil, context.DeadlineExceeded
			}
			return 0, nil, err
		}
	)
	for {
		if c.opt.PingInterval > 0 && !c.isClient {
			_ = c.nc.SetReadDeadline(time.Now().Add(c.opt.PingInterval + c.opt.PongWait))
		} else if dl, ok := ctx.Deadline(); ok {
			_ = c.nc.SetReadDeadline(dl)
		} else {
			_ = c.nc.SetReadDeadline(time.Time{})
		}
		f, err := c.readFrame()
		if err != nil {
			var ce *CloseError
			if errors.As(err, &ce) {
				return finish(err)
			}
			if errors.Is(err, io.EOF) && !inMsg && c.wasClosed() {
				return finish(c.closeErr())
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() && !interrupted() {
				c.CloseNow()
				return finish(errors.New("websocket: the peer stopped answering"))
			}
			c.CloseNow()
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return finish(err)
		}
		switch f.op {
		case opPing:
			if err := c.writeFrame(ctx, opPong, f.payload); err != nil {
				return finish(err)
			}
		case opPong:
			// any frame resets the idle deadline at the top of the loop
		case opClose:
			ce := &CloseError{Code: CloseNoStatus}
			if len(f.payload) == 1 {
				return finish(c.fail(CloseProtocolError, "a close frame body is empty or at least 2 bytes"))
			}
			if len(f.payload) >= 2 {
				ce.Code = int(binary.BigEndian.Uint16(f.payload))
				if !validCloseCode(ce.Code) {
					return finish(c.fail(CloseProtocolError, "invalid close code"))
				}
				if !utf8.Valid(f.payload[2:]) {
					return finish(c.fail(CloseInvalidPayload, "close reason is not UTF-8"))
				}
				ce.Reason = string(f.payload[2:])
			}
			c.mu.Lock()
			c.closeRecv = ce
			c.mu.Unlock()
			echo := ce.Code
			if ce.Code == CloseNoStatus {
				echo = CloseNormal
			}
			_ = c.Close(echo, "")
			c.CloseNow()
			return finish(ce)
		case opText, opBinary:
			if inMsg {
				return finish(c.fail(CloseProtocolError, "a new message began before the previous one finished"))
			}
			msgOp, inMsg, checked = f.op, true, 0
			msg = append(msg[:0], f.payload...)
			if f.fin {
				return c.complete(msgOp, msg, finish)
			}
			if msgOp == opText {
				var ok bool
				if checked, ok = utf8Advance(msg, checked); !ok {
					return finish(c.fail(CloseInvalidPayload, "text message is not valid UTF-8"))
				}
			}
		case opContinuation:
			if !inMsg {
				return finish(c.fail(CloseProtocolError, "continuation frame without a message to continue"))
			}
			if int64(len(msg)+len(f.payload)) > c.opt.MaxMessageBytes {
				return finish(c.fail(CloseMessageTooBig, fmt.Sprintf("message exceeds %d bytes", c.opt.MaxMessageBytes)))
			}
			msg = append(msg, f.payload...)
			if f.fin {
				return c.complete(msgOp, msg, finish)
			}
			if msgOp == opText { // fail fast: do not wait for the end of a message that is already invalid
				var ok bool
				if checked, ok = utf8Advance(msg, checked); !ok {
					return finish(c.fail(CloseInvalidPayload, "text message is not valid UTF-8"))
				}
			}
		default:
			return finish(c.fail(CloseProtocolError, fmt.Sprintf("unknown opcode %d", f.op)))
		}
	}
}

func (c *Conn) complete(op byte, msg []byte, finish func(error) (MessageType, []byte, error)) (MessageType, []byte, error) {
	if op == opText {
		if !utf8.Valid(msg) {
			return finish(c.fail(CloseInvalidPayload, "text message is not valid UTF-8"))
		}
		return Text, msg, nil
	}
	return Binary, msg, nil
}

// utf8Advance checks b[from:] (from is a rune boundary) for a fragment of a
// text message: whole runes must be valid, and a sequence cut off at the end
// must be a legal start of one. It returns the boundary before that tail.
func utf8Advance(b []byte, from int) (int, bool) {
	i := from
	for i < len(b) {
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			return i, utf8Incomplete(b[i:])
		}
		i += size
	}
	return i, true
}

// utf8Incomplete reports whether t is a legal but unfinished UTF-8 sequence
// (RFC 3629: no overlong forms, surrogates or code points past U+10FFFF).
func utf8Incomplete(t []byte) bool {
	need := 0
	switch lead := t[0]; {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 2
	case lead >= 0xE0 && lead <= 0xEF:
		need = 3
	case lead >= 0xF0 && lead <= 0xF4:
		need = 4
	default:
		return false
	}
	if len(t) >= need {
		return false // long enough to decode, so it is invalid, not unfinished
	}
	for i, c := range t[1:] {
		lo, hi := byte(0x80), byte(0xBF)
		if i == 0 {
			switch t[0] {
			case 0xE0:
				lo = 0xA0
			case 0xED:
				hi = 0x9F
			case 0xF0:
				lo = 0x90
			case 0xF4:
				hi = 0x8F
			}
		}
		if c < lo || c > hi {
			return false
		}
	}
	return true
}

func (c *Conn) wasClosed() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closed || c.closeSent }

func (c *Conn) closeErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeRecv != nil {
		return c.closeRecv
	}
	return ErrClosed
}

func validCloseCode(c int) bool {
	switch {
	case c >= 1000 && c <= 1003, c >= 1007 && c <= 1011, c >= 3000 && c <= 4999:
		return true
	}
	return false
}
