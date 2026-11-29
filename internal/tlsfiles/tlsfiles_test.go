package tlsfiles

import (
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
)

// pki writes a CA, a server certificate for 127.0.0.1/"svc" and a client
// certificate, all signed by the CA, and returns their paths.
func pki(t *testing.T) (dir string, ca *x509.Certificate, caKey *ecdsa.PrivateKey) {
	t.Helper()
	dir = t.TempDir()
	caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	ca, _ = x509.ParseCertificate(der)
	write(t, dir, "ca.pem", "CERTIFICATE", der)
	leaf(t, dir, "server", ca, caKey, x509.ExtKeyUsageServerAuth)
	leaf(t, dir, "client", ca, caKey, x509.ExtKeyUsageClientAuth)
	return dir, ca, caKey
}

func leaf(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, use x509.ExtKeyUsage) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{use},
		DNSNames: []string{"svc"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
	write(t, dir, name+".pem", "CERTIFICATE", der)
	kd, _ := x509.MarshalECPrivateKey(k)
	write(t, dir, name+"-key.pem", "EC PRIVATE KEY", kd)
}

func write(t *testing.T, dir, name, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A real handshake: a server that requires a client certificate signed by the
// CA accepts the client built from the files, and nothing else.
func TestClientVerifiesTheServerAndPresentsItsCertificate(t *testing.T) {
	dir, ca, _ := pki(t)
	p := func(n string) string { return filepath.Join(dir, n) }
	srvCert, err := tls.LoadX509KeyPair(p("server.pem"), p("server-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{srvCert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert})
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
			_ = c.(*tls.Conn).Handshake()
			_, _ = c.Write([]byte("ok"))
			c.Close()
		}
	}()
	dialWith := func(f Files) error {
		tc, err := Client(f)
		if err != nil {
			return err
		}
		c, err := tls.Dial("tcp", ln.Addr().String(), tc)
		if err != nil {
			return err
		}
		defer c.Close()
		buf := make([]byte, 2)
		_, err = c.Read(buf)
		return err
	}
	if err := dialWith(Files{CA: p("ca.pem"), Cert: p("client.pem"), Key: p("client-key.pem")}); err != nil {
		t.Fatalf("mutual TLS with the right files: %v", err)
	}
	if err := dialWith(Files{CA: p("ca.pem"), Cert: p("client.pem"), Key: p("client-key.pem"), ServerName: "svc"}); err != nil {
		t.Fatalf("server name override: %v", err)
	}
	if err := dialWith(Files{CA: p("ca.pem"), Cert: p("client.pem"), Key: p("client-key.pem"), ServerName: "other"}); err == nil {
		t.Fatal("a certificate for another name is refused")
	}
	if err := dialWith(Files{Cert: p("client.pem"), Key: p("client-key.pem")}); err == nil {
		t.Fatal("without tls_ca_file a private CA is not trusted")
	}
	if err := dialWith(Files{CA: p("ca.pem")}); err == nil {
		t.Fatal("a server that requires a client certificate refuses a client without one")
	}
}

func TestBadFilesFailAtStartup(t *testing.T) {
	dir, _, _ := pki(t)
	p := func(n string) string { return filepath.Join(dir, n) }
	_ = os.WriteFile(p("junk.pem"), []byte("not a certificate"), 0o600)
	for _, tc := range []struct {
		f    Files
		want string
	}{
		{Files{CA: p("missing.pem")}, "reading tls_ca_file"},
		{Files{CA: p("junk.pem")}, "holds no PEM certificates"},
		{Files{Cert: p("client.pem")}, "must be set together"},
		{Files{Cert: p("client.pem"), Key: p("server-key.pem")}, "loading tls_cert_file"},
	} {
		if _, err := Client(tc.f); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.f, err, tc.want)
		}
	}
	if (Files{}).Set() || !(Files{ServerName: "x"}).Set() {
		t.Error("Set reports whether anything was given")
	}
}
