package netguard

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTeamTransferPublicAddressGuard(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "10.0.0.1", "172.31.0.1", "192.168.0.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "255.255.255.255", "2001:db8::1", "64:ff9b::a00:1", "2002:a00:1::", "fec0::1"} {
		t.Run(raw, func(t *testing.T) { require.False(t, GlobalAddress(netip.MustParseAddr(raw))) })
	}
	require.True(t, GlobalAddress(netip.MustParseAddr("93.184.216.34")))
	require.NoError(t, DialControl("tcp4", "93.184.216.34:443", nil))
	require.ErrorIs(t, DialControl("tcp4", "10.0.0.1:443", nil), ErrAddressBlocked)
	require.ErrorIs(t, DialControl("tcp6", "[::ffff:127.0.0.1]:443", nil), ErrAddressBlocked)
	require.ErrorIs(t, DialControl("tcp", "rebound.example.test:443", nil), ErrAddressBlocked)
	require.ErrorIs(t, DialControl("udp", "93.184.216.34:443", nil), ErrAddressBlocked)
}
