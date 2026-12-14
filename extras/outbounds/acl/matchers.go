package acl

import (
	"net"

	"golang.org/x/net/idna"
)

const (
	domainMatchExact = uint8(iota)
	domainMatchWildcard
	domainMatchSuffix
)

type hostMatcher interface {
	Match(HostInfo) bool
}

type ipMatcher struct {
	IP net.IP
}

func (m *ipMatcher) Match(host HostInfo) bool {
	return m.IP.Equal(host.IPv4) || m.IP.Equal(host.IPv6)
}

type cidrMatcher struct {
	IPNet *net.IPNet
}

func (m *cidrMatcher) Match(host HostInfo) bool {
	return m.IPNet.Contains(host.IPv4) || m.IPNet.Contains(host.IPv6)
}

type domainMatcher struct {
	Pattern string
	Mode    uint8
}

func hasDotSuffix(name, suffix string) bool {
	if len(name) <= len(suffix) {
		return false
	}
	dotIdx := len(name) - len(suffix) - 1
	return name[dotIdx] == '.' && name[dotIdx+1:] == suffix
}

func needsIDNA(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x80 {
			return true
		}
		if (b == 'x' || b == 'X') && i+3 < len(s) &&
			(s[i+1] == 'n' || s[i+1] == 'N') &&
			s[i+2] == '-' && s[i+3] == '-' {
			return true
		}
	}
	return false
}

func (m *domainMatcher) Match(host HostInfo) bool {
	name := host.Name
	if needsIDNA(name) {
		if unicodeName, err := idna.ToUnicode(name); err == nil {
			name = unicodeName
		}
	}
	switch m.Mode {
	case domainMatchExact:
		return name == m.Pattern
	case domainMatchWildcard:
		return deepMatchRune([]rune(name), []rune(m.Pattern))
	case domainMatchSuffix:
		return name == m.Pattern || hasDotSuffix(name, m.Pattern)
	default:
		return false // Invalid mode
	}
}

func deepMatchRune(str, pattern []rune) bool {
	for len(pattern) > 0 {
		switch pattern[0] {
		default:
			if len(str) == 0 || str[0] != pattern[0] {
				return false
			}
		case '*':
			return deepMatchRune(str, pattern[1:]) ||
				(len(str) > 0 && deepMatchRune(str[1:], pattern))
		}
		str = str[1:]
		pattern = pattern[1:]
	}
	return len(str) == 0 && len(pattern) == 0
}

type allMatcher struct{}

func (m *allMatcher) Match(host HostInfo) bool {
	return true
}
