package ws

import (
	"bufio"
	"context"
	"net"
	"testing"
	"time"
)

// FuzzReadMessage feeds arbitrary bytes to a server connection as if a client
// had sent them. Whatever they are, reading ends (with a message, a close or an
// error), never panics, never hangs and never produces a message past the limit.
func FuzzReadMessage(f *testing.F) {
	masked := func(op byte, payload string) []byte {
		b := []byte{0x80 | op, 0x80 | byte(len(payload)), 1, 2, 3, 4}
		for i := 0; i < len(payload); i++ {
			b = append(b, payload[i]^byte(1+i%4))
		}
		return b
	}
	f.Add(masked(0x1, "hello"))
	f.Add(append(masked(0x1, "a")[:0:0], 0x01, 0x81, 1, 2, 3, 4, 'a'^1, 0x80, 0x81, 1, 2, 3, 4, 'b'^1)) // fragments
	f.Add(masked(0x8, "\x03\xe8bye"))
	f.Add(masked(0x9, "ping"))
	f.Add([]byte{0x81, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0xc1, 0x80, 0, 0, 0, 0})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		server, client := net.Pipe()
		defer server.Close()
		go func() {
			_, _ = client.Write(data)
			_ = client.Close()
		}()
		c := newConn(server, bufio.NewReader(server), false, Options{MaxMessageBytes: 1024, PingInterval: -1, WriteTimeout: 50 * time.Millisecond}, "")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for i := 0; i < 64; i++ {
			_, msg, err := c.ReadMessage(ctx)
			if err != nil {
				return
			}
			if len(msg) > 1024 {
				t.Fatalf("a message of %d bytes got past the 1024 byte limit", len(msg))
			}
		}
	})
}
