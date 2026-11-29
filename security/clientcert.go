package security

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/Octophyn/graft"
)

// ClientCertConfig configures ClientCert.
type ClientCertConfig struct {
	// Map turns a verified certificate into an identity (take the subject from
	// the CN, a SAN, a SPIFFE ID; assign roles). Default: the subject is the
	// common name, or the first DNS/email/URI SAN when there is none.
	Map func(cert *x509.Certificate) (graft.Identity, error)

	// Header, with TrustedProxies and Roots, reads the certificate from a
	// header set by a TLS-terminating proxy (nginx $ssl_client_escaped_cert,
	// an URL-escaped PEM) instead of from the connection. The chain is
	// verified here against Roots, and the header is honoured only from a
	// trusted peer.
	Header         string
	TrustedProxies []string
	Roots          *x509.CertPool
}

// ClientCert authenticates a caller by TLS client certificate (mutual TLS).
// Without Header, the server's tls.Config must request and verify client
// certificates (tls.VerifyClientCertIfGiven or RequireAndVerifyClientCert) and
// only a certificate Go verified is accepted. With Header it reads the
// certificate a trusted proxy forwards and verifies it itself (the chain must
// end at Roots; revocation is not checked). It returns an error when Header is
// set without TrustedProxies and Roots, or a trusted proxy does not parse.
func ClientCert(c ClientCertConfig) (Authenticator, error) {
	if c.Map == nil {
		c.Map = defaultCertIdentity
	}
	a := &clientCert{c: c}
	if c.Header != "" {
		if len(c.TrustedProxies) == 0 || c.Roots == nil {
			return nil, errors.New("security: ClientCert with a header needs TrustedProxies and Roots")
		}
		nets, err := parseNetworks(c.TrustedProxies)
		if err != nil {
			return nil, err
		}
		a.trusted = nets
	}
	return a, nil
}

type clientCert struct {
	c       ClientCertConfig
	trusted []netip.Prefix
}

func defaultCertIdentity(cert *x509.Certificate) (graft.Identity, error) {
	sub := cert.Subject.CommonName
	switch {
	case sub != "":
	case len(cert.DNSNames) > 0:
		sub = cert.DNSNames[0]
	case len(cert.EmailAddresses) > 0:
		sub = cert.EmailAddresses[0]
	case len(cert.URIs) > 0:
		sub = cert.URIs[0].String()
	default:
		return graft.Identity{}, invalid("client certificate names no subject")
	}
	return graft.Identity{Subject: sub, Claims: map[string]any{"cert_serial": cert.SerialNumber.String(), "cert_issuer": cert.Issuer.String()}}, nil
}

func (a *clientCert) Authenticate(r *http.Request) (graft.Identity, bool, error) {
	var cert *x509.Certificate
	if a.c.Header != "" {
		raw := r.Header.Get(a.c.Header)
		if raw == "" {
			return graft.Identity{}, false, nil
		}
		if !peerTrusted(r, a.trusted) {
			return graft.Identity{}, true, invalid("client certificate header from an untrusted peer")
		}
		var err error
		if cert, err = a.fromHeader(raw); err != nil {
			return graft.Identity{}, true, err
		}
	} else {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			return graft.Identity{}, false, nil
		}
		if len(r.TLS.VerifiedChains) == 0 {
			return graft.Identity{}, true, invalid("client certificate was not verified: configure tls.Config.ClientCAs and ClientAuth")
		}
		cert = r.TLS.PeerCertificates[0]
	}
	id, err := a.c.Map(cert)
	if err != nil {
		return graft.Identity{}, true, invalid("client certificate rejected")
	}
	return id, true, nil
}

func pemFrom(raw string, unescape func(string) (string, error)) *pem.Block {
	if u, err := unescape(raw); err == nil {
		raw = u
	}
	block, _ := pem.Decode([]byte(strings.TrimSpace(raw)))
	return block
}

func (a *clientCert) fromHeader(raw string) (*x509.Certificate, error) {
	// URL-escaped PEM. nginx ($ssl_client_escaped_cert) and Envoy escape spaces
	// as %20 and '+' as %2B, which PathUnescape reverses without touching a
	// literal '+' of the base64; form-style escaping (spaces as '+') is the
	// fallback when that does not yield a PEM block.
	block := pemFrom(raw, url.PathUnescape)
	if block == nil {
		block = pemFrom(raw, url.QueryUnescape)
	}
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, invalid("client certificate header is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, invalid("client certificate header does not parse")
	}
	_, err = cert.Verify(x509.VerifyOptions{Roots: a.c.Roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	if err != nil {
		return nil, invalid("client certificate is not valid for this service")
	}
	return cert, nil
}
