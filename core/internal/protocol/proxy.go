package protocol

import (
	"encoding/binary"
	"fmt"
	"io"
	"sync"

	"github.com/apernet/hysteria/core/v2/errors"

	"github.com/apernet/quic-go/quicvarint"
)

const (
	FrameTypeTCPRequest = 0x401

	// Max length values are for preventing DoS attacks

	MaxAddressLength = 2048
	MaxMessageLength = 2048
	MaxPaddingLength = 4096

	MaxDatagramFrameSize = 1200
	MaxUDPSize           = 4096

	maxVarInt1 = 63
	maxVarInt2 = 16383
	maxVarInt4 = 1073741823
	maxVarInt8 = 4611686018427387903

	tcpHeaderScratchSize = 512
	tcpWriteBufPoolSize  = 1280
)

var (
	tcpScratchPool = sync.Pool{
		New: func() any {
			b := new([tcpHeaderScratchSize]byte)
			return b
		},
	}
	tcpWriteBufPool = sync.Pool{
		New: func() any {
			b := new([tcpWriteBufPoolSize]byte)
			return b
		},
	}
)

// readVarintBuf reads a QUIC varint from r using scratch (len >= 8) with zero allocations.
func readVarintBuf(r io.Reader, scratch []byte) (uint64, error) {
	if _, err := io.ReadFull(r, scratch[:1]); err != nil {
		return 0, err
	}
	first := scratch[0]
	length := 1 << (first >> 6)
	if length == 1 {
		return uint64(first & 0x3f), nil
	}
	if _, err := io.ReadFull(r, scratch[1:length]); err != nil {
		return 0, err
	}
	val := uint64(first & 0x3f)
	for i := 1; i < length; i++ {
		val = (val << 8) | uint64(scratch[i])
	}
	return val, nil
}

// ReadVarint reads a QUIC varint from r without allocating a quicvarint.Reader.
func ReadVarint(r io.Reader) (uint64, error) {
	sp := tcpScratchPool.Get().(*[tcpHeaderScratchSize]byte)
	val, err := readVarintBuf(r, sp[:8])
	tcpScratchPool.Put(sp)
	return val, err
}

func discardN(r io.Reader, n int, scratch []byte) error {
	for n > 0 {
		chunk := min(n, len(scratch))
		readN, err := r.Read(scratch[:chunk])
		n -= readN
		if err != nil {
			if n == 0 && err == io.EOF {
				return nil
			}
			return err
		}
	}
	return nil
}

// TCPRequest format:
// 0x401 (QUIC varint)
// Address length (QUIC varint)
// Address (bytes)
// Padding length (QUIC varint)
// Padding (bytes)

func ReadTCPRequest(r io.Reader) (string, error) {
	sp := tcpScratchPool.Get().(*[tcpHeaderScratchSize]byte)
	defer tcpScratchPool.Put(sp)

	addrLen, err := readVarintBuf(r, sp[:8])
	if err != nil {
		return "", err
	}
	if addrLen == 0 || addrLen > MaxAddressLength {
		return "", errors.ProtocolError{Message: "invalid address length"}
	}
	var addr string
	if int(addrLen) <= len(sp) {
		addrBuf := sp[:addrLen]
		if _, err = io.ReadFull(r, addrBuf); err != nil {
			return "", err
		}
		addr = string(addrBuf)
	} else {
		addrBuf := make([]byte, addrLen)
		if _, err = io.ReadFull(r, addrBuf); err != nil {
			return "", err
		}
		addr = string(addrBuf)
	}
	paddingLen, err := readVarintBuf(r, sp[:8])
	if err != nil {
		return "", err
	}
	if paddingLen > MaxPaddingLength {
		return "", errors.ProtocolError{Message: "invalid padding length"}
	}
	if paddingLen > 0 {
		if err = discardN(r, int(paddingLen), sp[:]); err != nil {
			return "", err
		}
	}
	return addr, nil
}

func WriteTCPRequest(w io.Writer, addr string) error {
	paddingLen := tcpRequestPadding.Len()
	addrLen := len(addr)
	sz := int(quicvarint.Len(FrameTypeTCPRequest)) +
		int(quicvarint.Len(uint64(addrLen))) + addrLen +
		int(quicvarint.Len(uint64(paddingLen))) + paddingLen
	var buf []byte
	var bp *[tcpWriteBufPoolSize]byte
	if sz <= tcpWriteBufPoolSize {
		bp = tcpWriteBufPool.Get().(*[tcpWriteBufPoolSize]byte)
		buf = bp[:sz]
		defer tcpWriteBufPool.Put(bp)
	} else {
		buf = make([]byte, sz)
	}
	i := varintPut(buf, FrameTypeTCPRequest)
	i += varintPut(buf[i:], uint64(addrLen))
	i += copy(buf[i:], addr)
	i += varintPut(buf[i:], uint64(paddingLen))
	tcpRequestPadding.Fill(buf[i : i+paddingLen])
	_, err := w.Write(buf)
	return err
}

// TCPResponse format:
// Status (byte, 0=ok, 1=error)
// Message length (QUIC varint)
// Message (bytes)
// Padding length (QUIC varint)
// Padding (bytes)

func ReadTCPResponse(r io.Reader) (bool, string, error) {
	sp := tcpScratchPool.Get().(*[tcpHeaderScratchSize]byte)
	defer tcpScratchPool.Put(sp)

	if _, err := io.ReadFull(r, sp[:1]); err != nil {
		return false, "", err
	}
	status := sp[0]
	msgLen, err := readVarintBuf(r, sp[:8])
	if err != nil {
		return false, "", err
	}
	if msgLen > MaxMessageLength {
		return false, "", errors.ProtocolError{Message: "invalid message length"}
	}
	var msg string
	// No message is fine
	if msgLen > 0 {
		if int(msgLen) <= len(sp) {
			if _, err = io.ReadFull(r, sp[:msgLen]); err != nil {
				return false, "", err
			}
			msg = string(sp[:msgLen])
		} else {
			msgBuf := make([]byte, msgLen)
			if _, err = io.ReadFull(r, msgBuf); err != nil {
				return false, "", err
			}
			msg = string(msgBuf)
		}
	}
	paddingLen, err := readVarintBuf(r, sp[:8])
	if err != nil {
		return false, "", err
	}
	if paddingLen > MaxPaddingLength {
		return false, "", errors.ProtocolError{Message: "invalid padding length"}
	}
	if paddingLen > 0 {
		if err = discardN(r, int(paddingLen), sp[:]); err != nil {
			return false, "", err
		}
	}
	return status == 0, msg, nil
}

func WriteTCPResponse(w io.Writer, ok bool, msg string) error {
	paddingLen := tcpResponsePadding.Len()
	msgLen := len(msg)
	sz := 1 + int(quicvarint.Len(uint64(msgLen))) + msgLen +
		int(quicvarint.Len(uint64(paddingLen))) + paddingLen
	var buf []byte
	var bp *[tcpWriteBufPoolSize]byte
	if sz <= tcpWriteBufPoolSize {
		bp = tcpWriteBufPool.Get().(*[tcpWriteBufPoolSize]byte)
		buf = bp[:sz]
		defer tcpWriteBufPool.Put(bp)
	} else {
		buf = make([]byte, sz)
	}
	if ok {
		buf[0] = 0
	} else {
		buf[0] = 1
	}
	i := varintPut(buf[1:], uint64(msgLen))
	i += copy(buf[1+i:], msg)
	i += varintPut(buf[1+i:], uint64(paddingLen))
	tcpResponsePadding.Fill(buf[1+i : 1+i+paddingLen])
	_, err := w.Write(buf)
	return err
}

// UDPMessage format:
// Session ID (uint32 BE)
// Packet ID (uint16 BE)
// Fragment ID (uint8)
// Fragment count (uint8)
// Address length (QUIC varint)
// Address (bytes)
// Data...

type UDPMessage struct {
	SessionID uint32 // 4
	PacketID  uint16 // 2
	FragID    uint8  // 1
	FragCount uint8  // 1
	Addr      string // varint + bytes
	Data      []byte
}

func (m *UDPMessage) HeaderSize() int {
	lAddr := len(m.Addr)
	return 4 + 2 + 1 + 1 + int(quicvarint.Len(uint64(lAddr))) + lAddr
}

func (m *UDPMessage) Size() int {
	return m.HeaderSize() + len(m.Data)
}

func (m *UDPMessage) Serialize(buf []byte) int {
	// Make sure the buffer is big enough
	if len(buf) < m.Size() {
		return -1
	}
	binary.BigEndian.PutUint32(buf, m.SessionID)
	binary.BigEndian.PutUint16(buf[4:], m.PacketID)
	buf[6] = m.FragID
	buf[7] = m.FragCount
	i := varintPut(buf[8:], uint64(len(m.Addr)))
	i += copy(buf[8+i:], m.Addr)
	i += copy(buf[8+i:], m.Data)
	return 8 + i
}

func ParseUDPMessage(msg []byte) (*UDPMessage, error) {
	return ParseUDPMessageReuseAddr(msg, "")
}

// ParseUDPMessageReuseAddr is like ParseUDPMessage, but uses lastAddr as the
// address when the two are equal, instead of allocating a new string.
func ParseUDPMessageReuseAddr(msg []byte, lastAddr string) (*UDPMessage, error) {
	m := &UDPMessage{}
	if err := ParseUDPMessageInto(msg, m, lastAddr); err != nil {
		return nil, err
	}
	return m, nil
}

// ParseUDPMessageInto parses a UDPMessage directly into dst without allocating
// a UDPMessage struct, reusing lastAddr when equal to avoid string allocations.
func ParseUDPMessageInto(msg []byte, dst *UDPMessage, lastAddr string) error {
	if len(msg) < 8 {
		return io.ErrUnexpectedEOF
	}
	lAddr, n, err := quicvarint.Parse(msg[8:])
	if err != nil {
		return err
	}
	if lAddr == 0 || lAddr > MaxMessageLength {
		return errors.ProtocolError{Message: "invalid address length"}
	}
	bs := msg[8+n:]
	if len(bs) <= int(lAddr) {
		// We use <= instead of < here as we expect at least one byte of data after the address
		return errors.ProtocolError{Message: "invalid message length"}
	}
	dst.SessionID = binary.BigEndian.Uint32(msg)
	dst.PacketID = binary.BigEndian.Uint16(msg[4:])
	dst.FragID = msg[6]
	dst.FragCount = msg[7]
	dst.Data = bs[lAddr:]
	if string(bs[:lAddr]) == lastAddr {
		dst.Addr = lastAddr
	} else {
		dst.Addr = string(bs[:lAddr])
	}
	return nil
}

// varintPut is like quicvarint.Append, but instead of appending to a slice,
// it writes to a fixed-size buffer. Returns the number of bytes written.
func varintPut(b []byte, i uint64) int {
	if i <= maxVarInt1 {
		b[0] = uint8(i)
		return 1
	}
	if i <= maxVarInt2 {
		b[0] = uint8(i>>8) | 0x40
		b[1] = uint8(i)
		return 2
	}
	if i <= maxVarInt4 {
		b[0] = uint8(i>>24) | 0x80
		b[1] = uint8(i >> 16)
		b[2] = uint8(i >> 8)
		b[3] = uint8(i)
		return 4
	}
	if i <= maxVarInt8 {
		b[0] = uint8(i>>56) | 0xc0
		b[1] = uint8(i >> 48)
		b[2] = uint8(i >> 40)
		b[3] = uint8(i >> 32)
		b[4] = uint8(i >> 24)
		b[5] = uint8(i >> 16)
		b[6] = uint8(i >> 8)
		b[7] = uint8(i)
		return 8
	}
	panic(fmt.Sprintf("%#x doesn't fit into 62 bits", i))
}
