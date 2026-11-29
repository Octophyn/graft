package security

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/Octophyn/graft"
)

// PreAuthConfig configures PreAuthenticated.
type PreAuthConfig struct {
	// TrustedProxies are the addresses or CIDR ranges ("10.0.0.0/8") of the
	// gateway that authenticates callers and sets the headers. Required: a
	// header from any other peer is an attempt to forge an identity. The
	// gateway must overwrite (not pass through) these headers on every request,
	// and nothing else may reach the service from these addresses. A range
	// that contains every address (0.0.0.0/0, ::/0) is refused.
	TrustedProxies []string
	// SubjectHeader carries the user (default "X-Authenticated-User").
	SubjectHeader string
	// RolesHeader and ScopesHeader, when set, carry comma- (roles) or
	// space/comma- (scopes) separated lists.
	RolesHeader  string
	ScopesHeader string
	// Strip removes the headers before the request reaches a handler.
	Strip bool
}

// PreAuthenticated trusts an identity that a gateway or SSO proxy already
// established and passed in headers. A request from a peer outside
// TrustedProxies that carries the subject header is rejected, never treated as
// anonymous: that is someone trying to impersonate a user. It returns an error
// when no trusted proxy is configured or one does not parse.
func PreAuthenticated(c PreAuthConfig) (Authenticator, error) {
	if len(c.TrustedProxies) == 0 {
		return nil, errors.New("security: PreAuthenticated needs at least one trusted proxy")
	}
	if c.SubjectHeader == "" {
		c.SubjectHeader = "X-Authenticated-User"
	}
	nets, err := parseNetworks(c.TrustedProxies)
	if err != nil {
		return nil, err
	}
	return &preAuth{c: c, trusted: nets}, nil
}

type preAuth struct {
	c       PreAuthConfig
	trusted []netip.Prefix
}

// parseNetworks parses trusted proxy addresses and ranges. A range that
// contains every address is refused: it would trust any peer, which makes the
// identity headers forgeable by anyone.
func parseNetworks(in []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range in {
		if p, err := netip.ParsePrefix(s); err == nil {
			if p.Bits() == 0 {
				return nil, fmt.Errorf("security: trusted proxy range %s contains every address: name the proxy's own addresses", s)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("security: trusted proxy %q is neither an address nor a CIDR range", s)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// peerTrusted reports whether the TCP peer of r is in nets.
func peerTrusted(r *http.Request, nets []netip.Prefix) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range nets {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (p *preAuth) Authenticate(r *http.Request) (graft.Identity, bool, error) {
	sub := strings.TrimSpace(r.Header.Get(p.c.SubjectHeader))
	if sub == "" {
		return graft.Identity{}, false, nil
	}
	if !peerTrusted(r, p.trusted) {
		return graft.Identity{}, true, invalid("pre-authentication header from an untrusted peer")
	}
	id := graft.Identity{Subject: sub}
	if p.c.RolesHeader != "" {
		id.Roles = splitList(r.Header.Get(p.c.RolesHeader))
	}
	if p.c.ScopesHeader != "" {
		id.Scopes = splitList(r.Header.Get(p.c.ScopesHeader))
	}
	if p.c.Strip {
		r.Header.Del(p.c.SubjectHeader)
		if p.c.RolesHeader != "" {
			r.Header.Del(p.c.RolesHeader)
		}
		if p.c.ScopesHeader != "" {
			r.Header.Del(p.c.ScopesHeader)
		}
	}
	return id, true, nil
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}
