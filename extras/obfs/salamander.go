package obfs

import (
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net"

	"golang.org/x/crypto/blake2b"
)

const (
	smPSKMinLen    = 4
	smSaltLen      = 8
	smKeyLen       = blake2b.Size256
	smKeyBlockSize = smKeyLen * 8 // 256 bytes for wide SIMD XORBytes slices
)

var _ obfuscator = (*salamanderObfuscator)(nil)

var ErrPSKTooShort = fmt.Errorf("PSK must be at least %d bytes", smPSKMinLen)

// salamanderObfuscator is an obfuscator that obfuscates each packet with
// the BLAKE2b-256 hash of a pre-shared key combined with a random salt.
// Packet format: [8-byte salt][payload]
type salamanderObfuscator struct {
	PSK []byte
}

func newSalamanderObfuscator(psk []byte) (*salamanderObfuscator, error) {
	if len(psk) < smPSKMinLen {
		return nil, ErrPSKTooShort
	}
	pskCopy := append([]byte(nil), psk...)
	return &salamanderObfuscator{
		PSK: pskCopy,
	}, nil
}

// WrapPacketConnSalamander wraps conn with Salamander obfuscation: each
// outbound packet is XOR'd with BLAKE2b-256(PSK || random salt) and the
// 8-byte salt is prepended on the wire.
func WrapPacketConnSalamander(conn net.PacketConn, psk []byte) (net.PacketConn, error) {
	ob, err := newSalamanderObfuscator(psk)
	if err != nil {
		return nil, err
	}
	return wrapPacketConn(conn, ob), nil
}

func (o *salamanderObfuscator) Obfuscate(in, out []byte) int {
	outLen := len(in) + smSaltLen
	if len(out) < outLen {
		return 0
	}
	binary.LittleEndian.PutUint64(out[:smSaltLen], rand.Uint64())
	key := o.key(out[:smSaltLen])
	xorKeyStream(out[smSaltLen:outLen], in, &key)
	return outLen
}

func (o *salamanderObfuscator) Deobfuscate(in, out []byte) int {
	outLen := len(in) - smSaltLen
	if outLen <= 0 || len(out) < outLen {
		return 0
	}
	key := o.key(in[:smSaltLen])
	xorKeyStream(out[:outLen], in[smSaltLen:], &key)
	return outLen
}

func (o *salamanderObfuscator) key(salt []byte) [smKeyLen]byte {
	var stackBuf [256]byte
	total := len(o.PSK) + smSaltLen
	var keyInput []byte
	if total <= len(stackBuf) {
		keyInput = stackBuf[:total]
	} else {
		keyInput = make([]byte, total)
	}
	copy(keyInput, o.PSK)
	copy(keyInput[len(o.PSK):], salt[:smSaltLen])
	return blake2b.Sum256(keyInput)
}

func xorKeyStream(dst, src []byte, key *[smKeyLen]byte) {
	n := len(src)
	if n <= smKeyLen {
		subtle.XORBytes(dst, src, key[:n])
		return
	}
	var block [smKeyBlockSize]byte
	for off := 0; off < smKeyBlockSize; off += smKeyLen {
		copy(block[off:], key[:])
	}
	i := 0
	for ; i+smKeyBlockSize <= n; i += smKeyBlockSize {
		subtle.XORBytes(dst[i:i+smKeyBlockSize], src[i:i+smKeyBlockSize], block[:])
	}
	if rem := n - i; rem > 0 {
		subtle.XORBytes(dst[i:n], src[i:n], block[:rem])
	}
}
