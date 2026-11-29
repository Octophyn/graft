package ws

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// echoServer accepts connections and echoes every message until it ends; the
// error that ended each session is reported on ended.
type echoServer struct {
	*httptest.Server
	ended chan error
}

func newServer(t *testing.T, opts AcceptOptions) *echoServer {
	t.Helper()
	es := &echoServer{ended: make(chan error, 8)}
	es.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, opts)
		if err != nil {
			var he *HandshakeError
			if errors.As(err, &he) {
				http.Error(w, he.Msg, he.Status)
			}
			return
		}
		for {
			typ, msg, err := c.ReadMessage(r.Context())
			if err != nil {
				es.ended <- err
				return
			}
			if err := c.WriteMessage(r.Context(), typ, msg); err != nil {
				es.ended <- err
				return
			}
		}
	}))
	t.Cleanup(es.Close)
	return es
}

func (e *echoServer) wsURL() string { return "ws" + strings.TrimPrefix(e.URL, "http") }

func dial(t *testing.T, e *echoServer, o DialOptions) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, _, err := Dial(ctx, e.wsURL()+"/ws", o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.CloseNow)
	return c
}

func read(t *testing.T, c *Conn) (MessageType, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	typ, msg, err := c.ReadMessage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return typ, string(msg)
}

func TestEchoTextAndBinaryAcrossFrameSizes(t *testing.T) {
	srv := newServer(t, AcceptOptions{Options: Options{MaxMessageBytes: 1 << 20}})
	c := dial(t, srv, DialOptions{})
	ctx := context.Background()
	for _, size := range []int{0, 1, 125, 126, 300, 65535, 65536, 200_000} {
		payload := bytes.Repeat([]byte("x"), size)
		if err := c.WriteMessage(ctx, Text, payload); err != nil {
			t.Fatal(err)
		}
		typ, got := read(t, c)
		if typ != Text || got != string(payload) {
			t.Fatalf("size %d: type %d, %d bytes back", size, typ, len(got))
		}
	}
	bin := []byte{0, 1, 2, 0xFF, 0xFE}
	_ = c.WriteMessage(ctx, Binary, bin)
	if typ, got := read(t, c); typ != Binary || got != string(bin) {
		t.Fatalf("%d %q", typ, got)
	}
	if err := c.WriteMessage(ctx, Text, []byte{0xFF, 0xFE}); err == nil {
		t.Fatal("a text message must be valid UTF-8 before it is sent")
	}
	if err := c.WriteMessage(ctx, 7, nil); err == nil {
		t.Fatal("unknown message type")
	}
	if c.RemoteAddr() == nil || c.Subprotocol() != "" {
		t.Fatal("accessors")
	}
}

func TestSubprotocolNegotiation(t *testing.T) {
	srv := newServer(t, AcceptOptions{Subprotocols: []string{"v2.graft", "v1.graft"}})
	if c := dial(t, srv, DialOptions{Subprotocols: []string{"other", "v1.graft"}}); c.Subprotocol() != "v1.graft" {
		t.Fatalf("the first offered subprotocol that the server supports: %q", c.Subprotocol())
	}
	if c := dial(t, srv, DialOptions{Subprotocols: []string{"nope"}}); c.Subprotocol() != "" {
		t.Fatalf("no common subprotocol: %q", c.Subprotocol())
	}
}

func TestHandshakeValidation(t *testing.T) {
	srv := newServer(t, AcceptOptions{})
	do := func(method string, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+"/ws", nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	good := map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	if r := do("GET", nil); r.StatusCode != 400 {
		t.Errorf("a plain GET is a bad request: %d", r.StatusCode)
	}
	if r := do("POST", good); r.StatusCode != 405 {
		t.Errorf("POST: %d", r.StatusCode)
	}
	if r := do("GET", with("Sec-WebSocket-Version", "8")); r.StatusCode != 426 || r.Header.Get("Sec-WebSocket-Version") != "13" {
		t.Errorf("wrong version tells the client what is supported: %d %v", r.StatusCode, r.Header)
	}
	if r := do("GET", with("Sec-WebSocket-Key", "")); r.StatusCode != 400 {
		t.Errorf("missing key: %d", r.StatusCode)
	}
	if r := do("GET", with("Sec-WebSocket-Key", "not-base64!!")); r.StatusCode != 400 {
		t.Errorf("malformed key: %d", r.StatusCode)
	}
	if r := do("GET", with("Sec-WebSocket-Key", "c2hvcnQ=")); r.StatusCode != 400 {
		t.Errorf("a key that does not decode to 16 bytes: %d", r.StatusCode)
	}
	if r := do("GET", with("Connection", "keep-alive")); r.StatusCode != 400 {
		t.Errorf("no Upgrade token in Connection: %d", r.StatusCode)
	}
	// RFC 6455 section 1.3's example
	if acceptKey("dGhlIHNhbXBsZSBub25jZQ==") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatal("Sec-WebSocket-Accept must follow the RFC")
	}
}

func TestOriginChecks(t *testing.T) {
	try := func(opts AcceptOptions, origin string) int {
		srv := newServer(t, opts)
		req, _ := http.NewRequest("GET", srv.URL+"/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	host := func(s *echoServer) string { return s.URL }
	same := newServer(t, AcceptOptions{})
	if code := try(AcceptOptions{}, "http://evil.example"); code != 403 {
		t.Errorf("a cross-site browser origin is refused by default: %d", code)
	}
	if code := try(AcceptOptions{}, ""); code != 101 {
		t.Errorf("clients that send no Origin (not browsers) are allowed: %d", code)
	}
	_ = host
	_ = same
	if code := try(AcceptOptions{Origins: []string{"https://app.example.com"}}, "https://app.example.com"); code != 101 {
		t.Errorf("a listed origin: %d", code)
	}
	if code := try(AcceptOptions{Origins: []string{"https://app.example.com"}}, "https://other.example.com"); code != 403 {
		t.Errorf("an unlisted origin: %d", code)
	}
	if code := try(AcceptOptions{Origins: []string{"*"}}, "https://anything.example"); code != 101 {
		t.Errorf("wildcard: %d", code)
	}
	// the same host is allowed without configuration
	srv := newServer(t, AcceptOptions{})
	req, _ := http.NewRequest("GET", srv.URL+"/ws", nil)
	for k, v := range map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Origin": srv.URL} {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 101 {
		t.Fatalf("same-origin page: %v %v", res, err)
	}
	res.Body.Close()
}

// ---- raw protocol: a hand-written client for frames a real client never sends

type raw struct {
	t  *testing.T
	nc net.Conn
	br *bufio.Reader
}

func rawDial(t *testing.T, e *echoServer) *raw {
	t.Helper()
	nc, err := net.Dial("tcp", strings.TrimPrefix(e.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	fmt.Fprintf(nc, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(nc)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != 101 {
		t.Fatalf("%v %v", res, err)
	}
	return &raw{t, nc, br}
}

// send writes one frame, masked unless unmasked is set.
func (r *raw) send(first byte, payload []byte, unmasked bool) {
	r.t.Helper()
	var b bytes.Buffer
	b.WriteByte(first)
	mk := [4]byte{1, 2, 3, 4}
	m := byte(0x80)
	if unmasked {
		m = 0
	}
	switch l := len(payload); {
	case l <= 125:
		b.WriteByte(m | byte(l))
	case l <= 0xFFFF:
		b.WriteByte(m | 126)
		_ = binary.Write(&b, binary.BigEndian, uint16(l))
	default:
		b.WriteByte(m | 127)
		_ = binary.Write(&b, binary.BigEndian, uint64(l))
	}
	if !unmasked {
		b.Write(mk[:])
	}
	for i, c := range payload {
		if unmasked {
			b.WriteByte(c)
		} else {
			b.WriteByte(c ^ mk[i%4])
		}
	}
	if _, err := r.nc.Write(b.Bytes()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *raw) frame() (op byte, payload []byte) {
	r.t.Helper()
	_ = r.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	var h [2]byte
	if _, err := io.ReadFull(r.br, h[:]); err != nil {
		r.t.Fatalf("reading a frame: %v", err)
	}
	l := int(h[1] & 0x7F)
	switch l {
	case 126:
		var b [2]byte
		_, _ = io.ReadFull(r.br, b[:])
		l = int(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		_, _ = io.ReadFull(r.br, b[:])
		l = int(binary.BigEndian.Uint64(b[:]))
	}
	payload = make([]byte, l)
	_, _ = io.ReadFull(r.br, payload)
	return h[0] & 0x0F, payload
}

// expectClose reads frames until a close frame and returns its code.
func (r *raw) expectClose() int {
	r.t.Helper()
	for {
		op, p := r.frame()
		if op == opClose {
			if len(p) < 2 {
				return CloseNoStatus
			}
			return int(binary.BigEndian.Uint16(p))
		}
	}
}

func closePayload(code int, reason string) []byte {
	b := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(b, uint16(code))
	copy(b[2:], reason)
	return b
}

func TestProtocolViolationsCloseWithTheRightCode(t *testing.T) {
	cases := []struct {
		name string
		do   func(r *raw)
		want int
	}{
		{"an unmasked client frame", func(r *raw) { r.send(0x81, []byte("hi"), true) }, CloseProtocolError},
		{"reserved bits set", func(r *raw) { r.send(0xC1, []byte("hi"), false) }, CloseProtocolError},
		{"an unknown opcode", func(r *raw) { r.send(0x83, nil, false) }, CloseProtocolError},
		{"a continuation with nothing to continue", func(r *raw) { r.send(0x80, []byte("x"), false) }, CloseProtocolError},
		{"a new message in the middle of one", func(r *raw) { r.send(0x01, []byte("a"), false); r.send(0x81, []byte("b"), false) }, CloseProtocolError},
		{"a fragmented ping", func(r *raw) { r.send(0x09, []byte("x"), false) }, CloseProtocolError},
		{"a ping over 125 bytes", func(r *raw) { r.send(0x89, bytes.Repeat([]byte("p"), 126), false) }, CloseProtocolError},
		{"a one-byte close body", func(r *raw) { r.send(0x88, []byte{0x03}, false) }, CloseProtocolError},
		{"an invalid close code", func(r *raw) { r.send(0x88, closePayload(999, ""), false) }, CloseProtocolError},
		{"a close code that is never sent (1006)", func(r *raw) { r.send(0x88, closePayload(1006, ""), false) }, CloseProtocolError},
		{"invalid UTF-8 in a text message", func(r *raw) { r.send(0x81, []byte{0xFF, 0xFE, 0xFD}, false) }, CloseInvalidPayload},
		{"invalid UTF-8 split across fragments", func(r *raw) { r.send(0x01, []byte{0xC3}, false); r.send(0x80, []byte{0x28}, false) }, CloseInvalidPayload},
		{"invalid UTF-8 in a close reason", func(r *raw) { r.send(0x88, append(closePayload(1000, ""), 0xFF), false) }, CloseInvalidPayload},
		{"a message over the limit", func(r *raw) { r.send(0x82, bytes.Repeat([]byte("z"), 2000), false) }, CloseMessageTooBig},
		{"fragments that add up over the limit", func(r *raw) {
			r.send(0x02, bytes.Repeat([]byte("z"), 800), false)
			r.send(0x00, bytes.Repeat([]byte("z"), 800), false)
		}, CloseMessageTooBig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newServer(t, AcceptOptions{Options: Options{MaxMessageBytes: 1024}})
			r := rawDial(t, srv)
			tc.do(r)
			if got := r.expectClose(); got != tc.want {
				t.Fatalf("closed with %d, want %d", got, tc.want)
			}
			select {
			case <-srv.ended:
			case <-time.After(3 * time.Second):
				t.Fatal("the session handler must end")
			}
		})
	}
}

func TestFragmentationAndInterleavedControlFrames(t *testing.T) {
	srv := newServer(t, AcceptOptions{})
	r := rawDial(t, srv)
	r.send(0x01, []byte("hel"), false) // text, not final
	r.send(0x89, []byte("mid"), false) // a ping in the middle of the message
	r.send(0x00, []byte("lo "), false) // continuation
	r.send(0x80, []byte("world"), false)
	op, p := r.frame()
	if op != opPong || string(p) != "mid" {
		t.Fatalf("the ping is answered at once: op=%d %q", op, p)
	}
	op, p = r.frame()
	if op != opText || string(p) != "hello world" {
		t.Fatalf("the message is reassembled: op=%d %q", op, p)
	}
	// a multi-byte character split across fragments is valid
	r.send(0x01, []byte{0xC3}, false)
	r.send(0x80, []byte{0xA9}, false)
	if op, p = r.frame(); op != opText || string(p) != "é" {
		t.Fatalf("op=%d %q", op, p)
	}
	// an empty ping and an unsolicited pong are fine
	r.send(0x89, nil, false)
	r.send(0x8A, []byte("unsolicited"), false)
	if op, p = r.frame(); op != opPong || len(p) != 0 {
		t.Fatalf("op=%d %q", op, p)
	}
}

func TestCloseHandshake(t *testing.T) {
	srv := newServer(t, AcceptOptions{})
	c := dial(t, srv, DialOptions{})
	if err := c.Close(CloseNormal, "bye"); err != nil {
		t.Fatal(err)
	}
	var sessionErr error
	select {
	case sessionErr = <-srv.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("the server must see the close")
	}
	var ce *CloseError
	if !errors.As(sessionErr, &ce) || ce.Code != CloseNormal || ce.Reason != "bye" || !IsNormalClose(sessionErr) {
		t.Fatalf("%v", sessionErr)
	}
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the connection ends once the handshake completes")
	}
	if err := c.WriteMessage(context.Background(), Text, []byte("late")); !errors.Is(err, ErrClosed) {
		t.Fatalf("writing after close: %v", err)
	}
	if err := c.Close(CloseNormal, ""); err != nil {
		t.Fatal("closing twice is harmless")
	}

	// a close with no status code is reported as 1005 and answered normally
	srv2 := newServer(t, AcceptOptions{})
	r := rawDial(t, srv2)
	r.send(0x88, nil, false)
	if code := r.expectClose(); code != CloseNormal {
		t.Fatalf("echoed as normal: %d", code)
	}
	var ce2 *CloseError
	if err := <-srv2.ended; !errors.As(err, &ce2) || ce2.Code != CloseNoStatus || !IsNormalClose(err) {
		t.Fatalf("%v", err)
	}
	if IsNormalClose(&CloseError{Code: CloseInternalError}) || IsNormalClose(errors.New("x")) {
		t.Fatal("only normal closes are normal")
	}
	// the reason is cut to fit a control frame
	srv3 := newServer(t, AcceptOptions{})
	c3 := dial(t, srv3, DialOptions{})
	_ = c3.Close(CloseGoingAway, strings.Repeat("é", 100))
	if err := <-srv3.ended; err == nil || !IsNormalClose(err) {
		t.Fatalf("%v", err)
	}
}

func TestServerInitiatedClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{})
		if err != nil {
			return
		}
		_ = c.Close(CloseGoingAway, "restarting")
	}))
	defer srv.Close()
	c, _, err := Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_, _, err = c.ReadMessage(context.Background())
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != CloseGoingAway || ce.Reason != "restarting" {
		t.Fatalf("%v", err)
	}
}

func TestKeepalivePingsAndDropsSilentPeers(t *testing.T) {
	// A peer that answers pings stays connected past PingInterval + PongWait ...
	srv := newServer(t, AcceptOptions{Options: Options{PingInterval: 40 * time.Millisecond, PongWait: 80 * time.Millisecond}})
	c := dial(t, srv, DialOptions{})
	got := make(chan error, 1)
	go func() { _, _, err := c.ReadMessage(context.Background()); got <- err }() // answers pings while reading
	select {
	case err := <-got:
		t.Fatalf("a responsive client must not be dropped: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	// ... one that never reads (so never pongs) is dropped.
	srv2 := newServer(t, AcceptOptions{Options: Options{PingInterval: 30 * time.Millisecond, PongWait: 50 * time.Millisecond}})
	r := rawDial(t, srv2)
	op, _ := r.frame()
	if op != opPing {
		t.Fatalf("the server pings idle clients: %d", op)
	}
	select {
	case err := <-srv2.ended:
		if err == nil || !strings.Contains(err.Error(), "stopped answering") {
			t.Fatalf("%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a silent peer must be dropped")
	}
	// a pong makes the server wait again
	srv3 := newServer(t, AcceptOptions{Options: Options{PingInterval: 30 * time.Millisecond, PongWait: 60 * time.Millisecond}})
	r3 := rawDial(t, srv3)
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		if op, p := r3.frame(); op == opPing {
			r3.send(0x8A, p, false)
		}
	}
	select {
	case err := <-srv3.ended:
		t.Fatalf("answering pings keeps the connection: %v", err)
	default:
	}
	if err := (&Conn{}).Ping(make([]byte, 126)); err == nil {
		t.Fatal("ping payload limit")
	}
}

func TestReadHonoursContextAndDroppedConnections(t *testing.T) {
	srv := newServer(t, AcceptOptions{})
	c := dial(t, srv, DialOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := c.ReadMessage(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("a read cut short closes the connection: it cannot be resumed")
	}

	// the server's end of a dropped connection
	srv2 := newServer(t, AcceptOptions{})
	r := rawDial(t, srv2)
	r.nc.Close()
	select {
	case err := <-srv2.ended:
		if err == nil || IsNormalClose(err) {
			t.Fatalf("a vanished peer is an error, not a normal close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the handler must notice")
	}
}

func TestConcurrentWritesAreSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{})
		if err != nil {
			return
		}
		var wg sync.WaitGroup
		for g := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 25 {
					_ = c.WriteMessage(r.Context(), Text, []byte(fmt.Sprintf("g%d-%d-%s", g, i, strings.Repeat("p", 300))))
				}
			}()
		}
		wg.Wait()
		_ = c.Close(CloseNormal, "")
	}))
	defer srv.Close()
	c, _, err := Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	n := 0
	for {
		_, msg, err := c.ReadMessage(context.Background())
		if err != nil {
			break
		}
		if !strings.HasPrefix(string(msg), "g") || !strings.HasSuffix(string(msg), strings.Repeat("p", 300)) {
			t.Fatalf("frames must not interleave: %q", msg)
		}
		n++
	}
	if n != 500 {
		t.Fatalf("%d messages", n)
	}
}

func TestWriteTimeoutFreesAStalledConnection(t *testing.T) {
	result := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{Options: Options{WriteTimeout: 150 * time.Millisecond, PingInterval: -1}})
		if err != nil {
			return
		}
		big := bytes.Repeat([]byte("s"), 1<<20)
		for range 200 { // the client never reads: the socket buffers fill up
			if err := c.WriteMessage(r.Context(), Binary, big); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}))
	defer srv.Close()
	r := rawDialURL(t, srv.URL)
	_ = r
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("writing to a client that never reads must time out")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled client must not hold the handler forever")
	}
}

func rawDialURL(t *testing.T, url string) *raw {
	t.Helper()
	nc, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	fmt.Fprintf(nc, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(nc)
	if res, err := http.ReadResponse(br, nil); err != nil || res.StatusCode != 101 {
		t.Fatalf("%v %v", res, err)
	}
	return &raw{t, nc, br} // and now deliberately never read
}

func TestAFrameHeaderCannotReserveMemoryItDoesNotFill(t *testing.T) {
	// A header that claims 8 MiB, then 100 bytes, then the peer disappears.
	server, client := net.Pipe()
	defer client.Close()
	c := newConn(server, bufio.NewReader(server), false, Options{MaxMessageBytes: 16 << 20, PingInterval: -1}, "")
	go func() {
		hdr := []byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0, 0x80, 0, 0, 1, 2, 3, 4} // binary, masked, length 8 MiB
		_, _ = client.Write(hdr)
		_, _ = client.Write(make([]byte, 100))
		client.Close()
	}()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _, err := c.ReadMessage(context.Background())
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("a truncated frame is an error")
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Fatalf("reading a frame that claims 8 MiB but sends 100 bytes allocated %d bytes: memory must follow the data that arrives, not the header's claim", grew)
	}
}

func TestLargeFramesStillArriveIntact(t *testing.T) {
	srv := newServer(t, AcceptOptions{Options: Options{MaxMessageBytes: 4 << 20}})
	c := dial(t, srv, DialOptions{Options: Options{MaxMessageBytes: 4 << 20}})
	payload := make([]byte, 3<<20+17)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	if err := c.WriteMessage(context.Background(), Binary, payload); err != nil {
		t.Fatal(err)
	}
	typ, got := read(t, c)
	if typ != Binary || got != string(payload) {
		t.Fatalf("a %d byte message must round-trip unchanged (got %d bytes)", len(payload), len(got))
	}
}

// A context cancelled without a deadline interrupts a handshake the server
// never answers, and header values cannot inject request lines.
func TestDialHonoursCancellationAndRejectsHeaderInjection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // accept and say nothing
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, _, err = Dial(ctx, "ws://"+ln.Addr().String()+"/", DialOptions{})
	if !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
		t.Fatalf("Dial must return the context's error promptly: %v after %v", err, time.Since(start))
	}
	_, _, err = Dial(context.Background(), "ws://"+ln.Addr().String()+"/", DialOptions{Header: http.Header{"X-A": {"v\r\nX-Evil: 1"}}})
	if err == nil || !strings.Contains(err.Error(), "would break the request") {
		t.Fatalf("a CR/LF in a header value must be refused: %v", err)
	}
}

func TestUTF8Advance(t *testing.T) {
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"hello", true}, {"κόσμε", true}, {"\xce", true}, {"\xe2\x82", true}, {"\xf0\x9f\x98", true},
		{"\xf4\x90", false},    // past U+10FFFF
		{"\xed\xa0", false},    // a surrogate
		{"\xe0\x80", false},    // overlong
		{"\xc0", false},        // never valid
		{"ok\xff", false},      // never valid
		{"\xce\xba\xe1", true}, // a whole rune, then a legal start
		{"\xf4\x90\x80\x80", false},
	} {
		if _, ok := utf8Advance([]byte(tc.in), 0); ok != tc.ok {
			t.Errorf("utf8Advance(%q) ok=%v, want %v", tc.in, ok, tc.ok)
		}
	}
}

// lateCtx is a context whose deadline has passed but whose timer has not
// fired yet: Deadline is in the past and Err is still nil. That is the window
// between the socket's read deadline (set to the context's) and the context
// expiring.
type lateCtx struct{ context.Context }

func (lateCtx) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }
func (lateCtx) Done() <-chan struct{}       { return nil }
func (lateCtx) Err() error                  { return nil }

// A read cut short by its deadline is an error even when the context has not
// noticed yet; it must never look like a successful, empty read.
func TestReadAtThePassedDeadlineIsNeverASuccess(t *testing.T) {
	srv := newServer(t, AcceptOptions{})
	c := dial(t, srv, DialOptions{})
	typ, msg, err := c.ReadMessage(lateCtx{context.Background()})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got (%v, %q, %v), want context.DeadlineExceeded", typ, msg, err)
	}
}
