package web

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func startServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	r := NewRouter()
	Get(r, "/ok", Endpoint[Empty, string]{Run: func(context.Context, Empty) (string, error) { return "ok", nil }})
	cfg.Port = 0
	s := NewServer(cfg, r, quietLog)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s
}

// request sends one HTTP/1.1 request on its own connection, kept open.
func request(t *testing.T, addr, extra string) (net.Conn, *http.Response) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(c, "GET /ok HTTP/1.1\r\nHost: x\r\n"+extra+"\r\n")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		_ = c.Close()
		return nil, nil
	}
	return c, res
}

// With max_connections reached, a new connection is not refused: it waits
// until one closes, then is served.
func TestMaxConnectionsQueuesTheNextConnection(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConnections = 2
	s := startServer(t, cfg)
	first, res := request(t, s.Addr(), "")
	if res == nil || res.StatusCode != 200 {
		t.Fatal("first connection")
	}
	second, _ := request(t, s.Addr(), "")
	if second == nil {
		t.Fatal("second connection")
	}
	defer second.Close()

	// The third connects (the kernel queues it) but is not served while two are open.
	third, err := net.DialTimeout("tcp", s.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	_, _ = io.WriteString(third, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
	_ = third.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := bufio.NewReader(third).ReadByte(); err == nil {
		t.Fatal("a third connection was served past max_connections")
	}
	// Closing one frees its slot: the waiting connection is served.
	_ = first.Close()
	_ = third.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, err := http.ReadResponse(bufio.NewReader(third), nil)
	if err != nil || got.StatusCode != 200 {
		t.Fatalf("the queued connection, once a slot freed: %v", err)
	}
}

func TestHSTSOnlyOnHTTPS(t *testing.T) {
	cfg := DefaultConfig()
	cfg.HSTS = HSTSConfig{Enabled: true, MaxAge: 8760 * time.Hour, IncludeSubdomains: true, Preload: true}
	s := startServer(t, cfg)
	c, res := request(t, s.Addr(), "X-Forwarded-Proto: https\r\n")
	if c == nil {
		t.Fatal("no response")
	}
	_ = c.Close()
	if got := res.Header.Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains; preload" {
		t.Fatalf("behind a TLS proxy: %q", got)
	}
	c, res = request(t, s.Addr(), "")
	if c == nil {
		t.Fatal("no response")
	}
	_ = c.Close()
	if got := res.Header.Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("not over plain HTTP: %q", got)
	}
	// Off by default.
	s2 := startServer(t, DefaultConfig())
	c, res = request(t, s2.Addr(), "X-Forwarded-Proto: https\r\n")
	if c == nil {
		t.Fatal("no response")
	}
	_ = c.Close()
	if res.Header.Get("Strict-Transport-Security") != "" {
		t.Fatal("HSTS must be opt-in")
	}
	if DefaultConfig().HSTS.MaxAge != 8760*time.Hour || DefaultConfig().MaxConnections != 10000 {
		t.Fatalf("defaults: %+v %d", DefaultConfig().HSTS, DefaultConfig().MaxConnections)
	}
}
