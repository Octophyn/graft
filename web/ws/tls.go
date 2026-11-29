package ws

import (
	"context"
	"crypto/tls"
	"net"
)

func tlsClient(ctx context.Context, nc net.Conn, serverName string) (net.Conn, error) {
	tc := tls.Client(nc, &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12})
	if err := tc.HandshakeContext(ctx); err != nil {
		nc.Close()
		return nil, err
	}
	return tc, nil
}
