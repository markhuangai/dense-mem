package netguard

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
)

var ErrAddressBlocked = errors.New("destination address is not globally routable")

// blockedPrefixes are special-purpose ranges that netip does not classify
// as private, loopback, link-local, or multicast but that must never be dialed.
var blockedPrefixes = func() []netip.Prefix {
	values := []string{
		"0.0.0.0/8",          // "this" network
		"100.64.0.0/10",      // carrier-grade NAT
		"192.0.0.0/24",       // IETF protocol assignments
		"192.0.2.0/24",       // TEST-NET-1
		"192.88.99.0/24",     // 6to4 relay anycast
		"198.18.0.0/15",      // benchmarking
		"198.51.100.0/24",    // TEST-NET-2
		"203.0.113.0/24",     // TEST-NET-3
		"240.0.0.0/4",        // reserved, including limited broadcast
		"64:ff9b::/96",       // NAT64 can embed internal IPv4 addresses
		"64:ff9b:1::/48",     // local-use NAT64
		"100::/64",           // discard-only
		"2001::/23",          // IETF protocol assignments, including Teredo
		"2001:db8::/32",      // documentation
		"2002::/16",          // 6to4 can embed internal IPv4 addresses
		"fec0::/10",          // deprecated site-local
		"169.254.169.254/32", // cloud instance metadata (also link-local)
	}
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}()

// GlobalAddress reports whether addr is a globally routable unicast
// address. IPv4-mapped IPv6 addresses are unmapped first so ::ffff:127.0.0.1
// cannot bypass the IPv4 rules.
func GlobalAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// DialControl runs after DNS resolution and before connect for every
// candidate address, so DNS rebinding cannot reach an internal address.
func DialControl(network, address string, _ syscall.RawConn) error {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return ErrAddressBlocked
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ErrAddressBlocked
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !GlobalAddress(addr) {
		return ErrAddressBlocked
	}
	return nil
}
