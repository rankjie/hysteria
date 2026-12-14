//go:build darwin

package server

import "golang.org/x/net/ipv4"

// ReadBatch satisfies quic-go's internal batchConn interface on Darwin, avoiding
// x/net/internal/socket.Conn.recvMsg's per-packet control-message and sockaddr
// heap allocations (Darwin batchSize is 1 anyway).
func (c *fastUDPConn) ReadBatch(ms []ipv4.Message, _ int) (int, error) {
	if len(ms) == 0 {
		return 0, nil
	}
	n, oobn, flags, ap, err := c.UDPConn.ReadMsgUDPAddrPort(ms[0].Buffers[0], ms[0].OOB)
	if err != nil {
		return 0, err
	}
	ms[0].N = n
	ms[0].NN = oobn
	ms[0].Flags = flags
	if ap.IsValid() {
		ms[0].Addr = c.lookupPeerAddr(ap)
	} else {
		ms[0].Addr = nil
	}
	return 1, nil
}
