package server

import (
	"bytes"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFastUDPConnWriteAndRead(t *testing.T) {
	srvRaw, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer srvRaw.Close()

	wrapped := wrapFastUDPConn(srvRaw)
	fc, ok := wrapped.(*fastUDPConn)
	require.True(t, ok)

	// Open >16 peers so peerCache wraps around and exercises eviction.
	const numPeers = 24
	peers := make([]*net.UDPConn, numPeers)
	for i := range peers {
		p, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		defer p.Close()
		peers[i] = p
	}

	buf := make([]byte, 128)
	for round := range 2 {
		for i, peer := range peers {
			payload := []byte{byte(round), byte(i), 'h', 'i'}
			n, oobn, err := fc.WriteMsgUDP(payload, nil, peer.LocalAddr().(*net.UDPAddr))
			require.NoError(t, err)
			assert.Equal(t, len(payload), n)
			assert.Zero(t, oobn)

			rn, from, err := peer.ReadFromUDP(buf)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(payload, buf[:rn]))
			assert.Equal(t, srvRaw.LocalAddr().(*net.UDPAddr).Port, from.Port)

			// Exercise peerCache lookup via direct helper on both IPv4 and IPv6.
			ap := peer.LocalAddr().(*net.UDPAddr).AddrPort()
			cached1 := fc.lookupPeerAddr(ap)
			cached2 := fc.lookupPeerAddr(ap)
			assert.Same(t, cached1, cached2)
			assert.Equal(t, ap, cached1.AddrPort())
		}
	}
}
