package httpclient

import (
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// blockedPrefixes are ranges beyond what netip's own predicates cover that a
// user-controlled URL must not reach. Each is either not routable on the public
// internet, or reaches an internal address by another name: 100.64.0.0/10 (shared
// address space, where some clouds put their metadata service), 0.0.0.0/8 (which
// Linux routes to this host), 192.0.0.0/24 (one cloud's metadata address),
// and the IPv6 forms that embed an IPv4 address (NAT64, 6to4, Teredo) and so can
// name 127.0.0.1 or 10.0.0.1 through a translator.
var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "2002::/16", "2001::/32", "2001:db8::/32", "100::/64", "fec0::/10", "::/96",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// blockedAddress reports addresses a user-controlled URL must not reach:
// loopback, private ranges, link-local (including the 169.254.169.254 cloud
// metadata service), unspecified, multicast, and the ranges in blockedPrefixes.
func blockedAddress(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// guardedDialer checks the address that is actually about to be connected to,
// after DNS resolution. Checking the hostname beforehand is not enough: a name
// can resolve to a private address, or change between the check and the
// connect (DNS rebinding). Control runs on the resolved IP, just before connect.
func guardedDialer() *net.Dialer {
	return &net.Dialer{
		Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("httpclient: refusing to connect to %q", address)
			}
			if blockedAddress(ip) {
				return &blockedError{ip: ip.String()}
			}
			return nil
		},
	}
}
