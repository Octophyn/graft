package rpc

import "time"

// Config is the "grpc" configuration section.
//
//	grpc:
//	  port: 50051
//	  tls_cert: /etc/tls/server.crt     # both, to serve TLS
//	  tls_key:  /etc/tls/server.key
//	  tls_client_ca: /etc/tls/ca.crt    # also requires client certificates (mTLS)
type Config struct {
	// Host is the address to listen on; empty listens on every interface.
	Host string `default:""`
	Port int    `default:"50051" validate:"min=0,max=65535"` // 0 = random free port
	// Disabled serves nothing on the network: the server only answers in-process
	// connections (Server.Conn), which is what tests want.
	Disabled bool

	// MaxRecvBytes caps the size of one received message.
	MaxRecvBytes int `config:"max_recv_bytes" default:"4194304" validate:"min=1024"`
	// MaxSendBytes caps the size of one sent message.
	MaxSendBytes int `config:"max_send_bytes" default:"4194304" validate:"min=1024"`
	// MaxHeaderBytes bounds the metadata of one call. gRPC's own default is 16
	// MiB, which lets every request make the server read and hold that much.
	MaxHeaderBytes       int `config:"max_header_bytes" default:"65536" validate:"min=1024"`
	MaxConcurrentStreams int `config:"max_concurrent_streams" default:"0" validate:"min=0"` // 0 = gRPC's default
	// KeepaliveTime is how long a connection may be idle before the server pings
	// the client.
	KeepaliveTime time.Duration `config:"keepalive_time" default:"1m" validate:"min=1s"`
	// KeepaliveTimeout is how long the server waits for a ping's answer before
	// closing the connection.
	KeepaliveTimeout time.Duration `config:"keepalive_timeout" default:"20s" validate:"min=1s"`
	KeepaliveMinTime time.Duration `config:"keepalive_min_time" default:"20s" validate:"min=1s"` // pings more often than this get GOAWAY

	// TLSCert and TLSKey are PEM files of the server's certificate and key; set
	// both to serve TLS.
	TLSCert string `config:"tls_cert"`
	// TLSKey is the PEM file of the server certificate's private key.
	TLSKey string `config:"tls_key"`
	// TLSClientCA is a PEM file of the CAs that sign client certificates; set it
	// to require mutual TLS.
	TLSClientCA string `config:"tls_client_ca"`

	// Reflection lets tools such as grpcurl list and describe the services:
	// "on", "off", or "auto" = on in dev/test and under `graft dev`.
	Reflection string `default:"auto" validate:"oneof=auto on off"`
	// Health serves grpc.health.v1.Health, reflecting the application's readiness.
	Health bool `default:"true"`

	// AccessLog writes one log line per call (method, status code, duration).
	AccessLog       bool          `config:"access_log" default:"true"`
	ShutdownTimeout time.Duration `config:"shutdown_timeout" default:"15s" validate:"min=1ms"` // drain, then force
}
