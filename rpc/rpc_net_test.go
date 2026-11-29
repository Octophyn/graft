package rpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/Octophyn/graft"
)

// ---- reflection

func reflectCall(t *testing.T, conn *grpc.ClientConn, req *reflectionv1.ServerReflectionRequest) (*reflectionv1.ServerReflectionResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, err := reflectionv1.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(req); err != nil {
		return nil, err
	}
	return stream.Recv()
}

func TestReflectionDescribesTypedServices(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		svc := greeter(s)
		ServerStream(svc, "Countdown", ServerStreamMethod[i32, i32]{Run: func(context.Context, i32, func(i32) error) error { return nil }})
		Bidi(svc, "Chat", BidiMethod[str, str]{Run: func(context.Context, func() (str, error), func(str) error) error { return nil }})
	})
	res, err := reflectCall(t, h.conn, &reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range res.GetListServicesResponse().GetService() {
		names = append(names, s.GetName())
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"demo.v1.Greeter", "grpc.health.v1.Health", "grpc.reflection.v1.ServerReflection"} {
		if !strings.Contains(joined, want) {
			t.Errorf("service %s is listed: %v", want, names)
		}
	}

	res, err = reflectCall(t, h.conn, &reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: "demo.v1.Greeter"}})
	if err != nil || res.GetFileDescriptorResponse() == nil {
		t.Fatalf("%v %v", res, err)
	}
	var fdp descriptorpb.FileDescriptorProto
	if err := proto.Unmarshal(res.GetFileDescriptorResponse().GetFileDescriptorProto()[0], &fdp); err != nil {
		t.Fatal(err)
	}
	if fdp.GetPackage() != "demo.v1" || len(fdp.GetService()) != 1 || fdp.GetService()[0].GetName() != "Greeter" {
		t.Fatalf("%v", &fdp)
	}
	methods := map[string]*descriptorpb.MethodDescriptorProto{}
	for _, m := range fdp.GetService()[0].GetMethod() {
		methods[m.GetName()] = m
	}
	if g := methods["Greet"]; g == nil || g.GetInputType() != ".google.protobuf.StringValue" || g.GetOutputType() != ".google.protobuf.StringValue" || g.GetServerStreaming() || g.GetClientStreaming() {
		t.Fatalf("%v", g)
	}
	if c := methods["Countdown"]; c == nil || !c.GetServerStreaming() || c.GetClientStreaming() || c.GetInputType() != ".google.protobuf.Int32Value" {
		t.Fatalf("%v", c)
	}
	if c := methods["Chat"]; c == nil || !c.GetServerStreaming() || !c.GetClientStreaming() {
		t.Fatalf("%v", c)
	}
	// the message types it refers to resolve, too (a tool needs them to build requests)
	res, err = reflectCall(t, h.conn, &reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_FileByFilename{FileByFilename: "google/protobuf/wrappers.proto"}})
	if err != nil || res.GetFileDescriptorResponse() == nil {
		t.Fatalf("%v %v", res, err)
	}
}

func TestReflectionIsOffInProdByDefaultAndSwitchable(t *testing.T) {
	prod := func(cfg map[string]any) *Server {
		var srv *Server
		app, err := graft.New(graft.WithLogger(quiet), graft.Profile("prod"), graft.WithConfig(configOf(cfg)), Module(),
			graft.NewModule("t", graft.Invoke(func(s *Server) { srv = s; greeter(s) })))
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = app.Stop(context.Background()) })
		return srv
	}
	srv := prod(map[string]any{"grpc": map[string]any{"disabled": true}})
	conn, _ := srv.Conn()
	if _, err := reflectCall(t, conn, &reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{}}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("no reflection in prod unless asked for: %v", err)
	}
	srv = prod(map[string]any{"grpc": map[string]any{"disabled": true, "reflection": "on"}})
	conn, _ = srv.Conn()
	if _, err := reflectCall(t, conn, &reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{}}); err != nil {
		t.Fatalf("reflection: on: %v", err)
	}
}

// ---- TLS

type pki struct {
	caFile, certFile, keyFile string
	pool                      *x509.CertPool
	client                    tls.Certificate
}

func newPKI(t *testing.T) pki {
	t.Helper()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	ca, _ := x509.ParseCertificate(caDER)
	issue := func(serial int64, cn string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour),
			NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"}}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		kb, _ := x509.MarshalECPrivateKey(key)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	}
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var p pki
	p.caFile = write("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	sc, sk := issue(2, "server", x509.ExtKeyUsageServerAuth)
	p.certFile, p.keyFile = write("server.pem", sc), write("server.key", sk)
	cc, ck := issue(3, "client", x509.ExtKeyUsageClientAuth)
	var err error
	if p.client, err = tls.X509KeyPair(cc, ck); err != nil {
		t.Fatal(err)
	}
	p.pool = x509.NewCertPool()
	p.pool.AddCert(ca)
	return p
}

func TestTLSAndMutualTLS(t *testing.T) {
	p := newPKI(t)
	h := start(t, map[string]any{"grpc": map[string]any{"port": 0, "tls_cert": p.certFile, "tls_key": p.keyFile, "tls_client_ca": p.caFile}}, func(s *Server) { greeter(s) })
	if _, err := h.srv.Conn(); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("Conn cannot silently downgrade a TLS server to plaintext: %v", err)
	}
	greet := func(conn *grpc.ClientConn) error {
		_, err := Call[str, str](conn, "demo.v1.Greeter", "Greet")(context.Background(), msg("tls"))
		return err
	}
	ok, err := Dial(h.srv.Addr(), WithTLS(&tls.Config{RootCAs: p.pool, Certificates: []tls.Certificate{p.client}, ServerName: "localhost"}))
	if err != nil {
		t.Fatal(err)
	}
	defer ok.Close()
	if err := greet(ok); err != nil {
		t.Fatalf("a client with a certificate from the CA connects: %v", err)
	}
	noCert, _ := Dial(h.srv.Addr(), WithTLS(&tls.Config{RootCAs: p.pool, ServerName: "localhost"}), WithDefaultTimeout(2*time.Second))
	defer noCert.Close()
	if err := greet(noCert); err == nil {
		t.Fatal("mTLS: a client without a certificate must be refused")
	}
	plain, _ := Dial(h.srv.Addr(), WithDefaultTimeout(2*time.Second))
	defer plain.Close()
	if err := greet(plain); err == nil {
		t.Fatal("a plaintext client must be refused by a TLS server")
	}
}

func TestServerOnlyTLS(t *testing.T) {
	p := newPKI(t)
	h := start(t, map[string]any{"grpc": map[string]any{"port": 0, "tls_cert": p.certFile, "tls_key": p.keyFile}}, func(s *Server) { greeter(s) })
	conn, _ := Dial(h.srv.Addr(), WithTLS(&tls.Config{RootCAs: p.pool, ServerName: "localhost"}))
	defer conn.Close()
	if r, err := Call[str, str](conn, "demo.v1.Greeter", "Greet")(context.Background(), msg("tls")); err != nil || r.Value != "hello tls" {
		t.Fatalf("%v %v", r, err)
	}
}
