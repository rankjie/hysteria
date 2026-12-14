package server

import (
	"net"
	"net/netip"
)

// fastUDPConn wraps *net.UDPConn to avoid per-packet net.ipToSockaddr and
// unix.anyToSockaddr allocations in quic-go's WriteMsgUDP calls by routing
// through WriteMsgUDPAddrPort. On Darwin it also provides an allocation-free
// ReadBatch implementation; on Linux it leaves ReadBatch to x/net's recvmmsg.
type fastUDPConn struct {
	*net.UDPConn
	peerCache [16]cachedPeerAddr
	peerNext  int
}

type cachedPeerAddr struct {
	ap   netip.AddrPort
	addr *net.UDPAddr
}

func wrapFastUDPConn(conn net.PacketConn) net.PacketConn {
	if uc, ok := conn.(*net.UDPConn); ok {
		return &fastUDPConn{UDPConn: uc}
	}
	return conn
}

func (c *fastUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if addr != nil {
		if ap := addr.AddrPort(); ap.IsValid() {
			return c.UDPConn.WriteMsgUDPAddrPort(b, oob, ap)
		}
	}
	return c.UDPConn.WriteMsgUDP(b, oob, addr)
}

func (c *fastUDPConn) lookupPeerAddr(ap netip.AddrPort) *net.UDPAddr {
	for i := range c.peerCache {
		if c.peerCache[i].addr != nil && c.peerCache[i].ap == ap {
			return c.peerCache[i].addr
		}
	}
	ua := net.UDPAddrFromAddrPort(ap)
	c.peerCache[c.peerNext] = cachedPeerAddr{ap: ap, addr: ua}
	c.peerNext = (c.peerNext + 1) & (len(c.peerCache) - 1)
	return ua
}
