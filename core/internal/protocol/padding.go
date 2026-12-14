package protocol

import (
	"math/rand/v2"
)

const (
	paddingChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

// padding specifies a half-open range [Min, Max).
type padding struct {
	Min int
	Max int
}

func (p padding) Len() int {
	return p.Min + rand.IntN(p.Max-p.Min)
}

// Fill writes len(dst) random alphanumeric ASCII bytes into dst without heap allocations.
func (p padding) Fill(dst []byte) {
	const alphaLen = uint32(len(paddingChars))
	i := 0
	for ; i+8 <= len(dst); i += 8 {
		v := rand.Uint64()
		dst[i] = paddingChars[(uint32(byte(v))*alphaLen)>>8]
		dst[i+1] = paddingChars[(uint32(byte(v>>8))*alphaLen)>>8]
		dst[i+2] = paddingChars[(uint32(byte(v>>16))*alphaLen)>>8]
		dst[i+3] = paddingChars[(uint32(byte(v>>24))*alphaLen)>>8]
		dst[i+4] = paddingChars[(uint32(byte(v>>32))*alphaLen)>>8]
		dst[i+5] = paddingChars[(uint32(byte(v>>40))*alphaLen)>>8]
		dst[i+6] = paddingChars[(uint32(byte(v>>48))*alphaLen)>>8]
		dst[i+7] = paddingChars[(uint32(byte(v>>56))*alphaLen)>>8]
	}
	if i < len(dst) {
		v := rand.Uint64()
		for ; i < len(dst); i++ {
			dst[i] = paddingChars[(uint32(byte(v))*alphaLen)>>8]
			v >>= 8
		}
	}
}

func (p padding) String() string {
	bs := make([]byte, p.Len())
	p.Fill(bs)
	return string(bs)
}

var (
	authRequestPadding  = padding{Min: 256, Max: 2048}
	authResponsePadding = padding{Min: 256, Max: 2048}
	tcpRequestPadding   = padding{Min: 64, Max: 512}
	tcpResponsePadding  = padding{Min: 128, Max: 1024}
)
