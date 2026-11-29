// Package tlsfiles builds the client side of a TLS connection from file paths
// given in configuration (tls_ca_file, tls_cert_file, tls_key_file,
// tls_server_name), for the drivers that connect to Redis, Kafka and NATS.
//
// It is internal to Graft: applications set those keys, or pass a
// *tls.Config in code.
package tlsfiles

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
)

// Files are the TLS settings of a client connection.
type Files struct {
	CA         string // PEM file of the CAs that sign the server's certificate (default: the system roots)
	Cert, Key  string // PEM files of a client certificate and its key, for mutual TLS
	ServerName string // the name to verify the server's certificate against (default: the host dialled)
}

// Set reports whether any setting was given: setting one turns TLS on.
func (f Files) Set() bool { return f.CA != "" || f.Cert != "" || f.Key != "" || f.ServerName != "" }

// Client builds the client configuration: TLS 1.2 or later, the server
// verified against CA (or the system roots), and the client certificate if
// one is given. Every problem with the files is reported at startup.
func Client(f Files) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: f.ServerName}
	if f.CA != "" {
		pem, err := os.ReadFile(f.CA)
		if err != nil {
			return nil, fmt.Errorf("reading tls_ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("tls_ca_file %s holds no PEM certificates", f.CA)
		}
		tc.RootCAs = pool
	}
	if (f.Cert == "") != (f.Key == "") {
		return nil, errors.New("tls_cert_file and tls_key_file must be set together")
	}
	if f.Cert != "" {
		cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
		if err != nil {
			return nil, fmt.Errorf("loading tls_cert_file and tls_key_file: %w", err)
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	return tc, nil
}
