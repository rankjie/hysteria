package acl

import (
	"encoding/binary"
	"net"
	"net/netip"

	"github.com/expr-lang/expr/ast"
	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	aclCacheShards     = 32
	maxFastUncachedCnt = 32
)

type fastOpKind uint8

const (
	fastOpConst fastOpKind = iota
	fastOpNot
	fastOpAnd
	fastOpOr
	fastOpProtoEq
	fastOpProtoNe
	fastOpProtoStrEq
	fastOpProtoStrNe
	fastOpPortEq
	fastOpPortNe
	fastOpPortLt
	fastOpPortLe
	fastOpPortGt
	fastOpPortGe
	fastOpPortRange
	fastOpHostEq
	fastOpHostNe
	fastOpAuthEq
	fastOpAuthNe
	fastOpIPv4
	fastOpIPv6
	fastOpCIDR4
	fastOpCIDR6
	fastOpDomainExact
	fastOpDomainSuffix
	fastOpHostMatcher
)

type fastNode struct {
	kind    fastOpKind
	boolVal bool
	proto   Protocol
	intVal  int
	intVal2 int
	strVal  string
	ip4     [4]byte
	ip6     [16]byte
	net4    uint32
	mask4   uint32
	prefix6 netip.Prefix
	matcher hostMatcher
	left    int32
	right   int32
}

// fastProgram is a flat, allocation-free native evaluator for common ACL rules.
type fastProgram struct {
	nodes []fastNode
	root  int32
}

func (p *fastProgram) eval(req *Request, host string, ipv4, ipv6 net.IP) bool {
	return p.evalNode(p.root, req, host, ipv4, ipv6)
}

func (p *fastProgram) evalNode(idx int32, req *Request, host string, ipv4, ipv6 net.IP) bool {
	n := &p.nodes[idx]
	switch n.kind {
	case fastOpConst:
		return n.boolVal
	case fastOpNot:
		return !p.evalNode(n.left, req, host, ipv4, ipv6)
	case fastOpAnd:
		return p.evalNode(n.left, req, host, ipv4, ipv6) && p.evalNode(n.right, req, host, ipv4, ipv6)
	case fastOpOr:
		return p.evalNode(n.left, req, host, ipv4, ipv6) || p.evalNode(n.right, req, host, ipv4, ipv6)
	case fastOpProtoEq:
		return req.Proto == n.proto
	case fastOpProtoNe:
		return req.Proto != n.proto
	case fastOpProtoStrEq:
		return req.Proto.String() == n.strVal
	case fastOpProtoStrNe:
		return req.Proto.String() != n.strVal
	case fastOpPortEq:
		return int(req.Port) == n.intVal
	case fastOpPortNe:
		return int(req.Port) != n.intVal
	case fastOpPortLt:
		return int(req.Port) < n.intVal
	case fastOpPortLe:
		return int(req.Port) <= n.intVal
	case fastOpPortGt:
		return int(req.Port) > n.intVal
	case fastOpPortGe:
		return int(req.Port) >= n.intVal
	case fastOpPortRange:
		port := int(req.Port)
		return port >= n.intVal && port <= n.intVal2
	case fastOpHostEq:
		return host == n.strVal
	case fastOpHostNe:
		return host != n.strVal
	case fastOpAuthEq:
		return req.AuthID == n.strVal
	case fastOpAuthNe:
		return req.AuthID != n.strVal
	case fastOpIPv4:
		return ipMatches4(ipv4, n.ip4) || ipMatches4(ipv6, n.ip4)
	case fastOpIPv6:
		return ipMatches16(ipv4, n.ip6) || ipMatches16(ipv6, n.ip6)
	case fastOpCIDR4:
		return ipMatchesCIDR4(ipv4, n.net4, n.mask4) || ipMatchesCIDR4(ipv6, n.net4, n.mask4)
	case fastOpCIDR6:
		return ipMatchesCIDR6(ipv4, n.prefix6) || ipMatchesCIDR6(ipv6, n.prefix6)
	case fastOpDomainExact:
		name := host
		if needsIDNA(name) {
			return n.matcher.Match(HostInfo{Name: name})
		}
		return name == n.strVal
	case fastOpDomainSuffix:
		name := host
		if needsIDNA(name) {
			return n.matcher.Match(HostInfo{Name: name})
		}
		return name == n.strVal || hasDotSuffix(name, n.strVal)
	case fastOpHostMatcher:
		return n.matcher.Match(HostInfo{Name: host, IPv4: ipv4, IPv6: ipv6})
	default:
		return false
	}
}

func isV4InV6(ip net.IP) bool {
	return len(ip) == 16 &&
		ip[0] == 0 && ip[1] == 0 && ip[2] == 0 && ip[3] == 0 &&
		ip[4] == 0 && ip[5] == 0 && ip[6] == 0 && ip[7] == 0 &&
		ip[8] == 0 && ip[9] == 0 && ip[10] == 0xff && ip[11] == 0xff
}

func ipMatches4(ip net.IP, target [4]byte) bool {
	if len(ip) == 4 {
		return ip[0] == target[0] && ip[1] == target[1] && ip[2] == target[2] && ip[3] == target[3]
	}
	if isV4InV6(ip) {
		return ip[12] == target[0] && ip[13] == target[1] && ip[14] == target[2] && ip[15] == target[3]
	}
	return false
}

func ipMatches16(ip net.IP, target [16]byte) bool {
	if len(ip) != 16 {
		return false
	}
	return [16]byte(ip) == target
}

func ipMatchesCIDR4(ip net.IP, net4, mask4 uint32) bool {
	if len(ip) == 4 {
		return (binary.BigEndian.Uint32(ip) & mask4) == net4
	}
	if isV4InV6(ip) {
		return (binary.BigEndian.Uint32(ip[12:16]) & mask4) == net4
	}
	return false
}

func ipMatchesCIDR6(ip net.IP, prefix netip.Prefix) bool {
	if len(ip) == 16 {
		return prefix.Contains(netip.AddrFrom16([16]byte(ip)))
	}
	if len(ip) == 4 {
		var b [16]byte
		b[10] = 0xff
		b[11] = 0xff
		copy(b[12:16], ip)
		return prefix.Contains(netip.AddrFrom16(b))
	}
	return false
}

type fastField uint8

const (
	fastFieldNone fastField = iota
	fastFieldProto
	fastFieldDstPort
	fastFieldDstHost
	fastFieldAuthID
)

func classifyFastField(node ast.Node) fastField {
	switch n := node.(type) {
	case *ast.IdentifierNode:
		if n.Value == "proto" {
			return fastFieldProto
		}
	case *ast.MemberNode:
		ident, ok := n.Node.(*ast.IdentifierNode)
		if !ok {
			return fastFieldNone
		}
		prop, ok := n.Property.(*ast.StringNode)
		if !ok {
			return fastFieldNone
		}
		switch ident.Value {
		case "dst":
			switch prop.Value {
			case "port":
				return fastFieldDstPort
			case "host":
				return fastFieldDstHost
			}
		case "auth":
			if prop.Value == "id" {
				return fastFieldAuthID
			}
		}
	}
	return fastFieldNone
}

func flipComparisonOp(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	default:
		return op
	}
}

type fastCompiler struct {
	nodes []fastNode
	cheap bool
}

func (c *fastCompiler) add(n fastNode) int32 {
	idx := int32(len(c.nodes))
	c.nodes = append(c.nodes, n)
	return idx
}

func (c *fastCompiler) compileHostMatcher(m hostMatcher) (int32, bool) {
	switch hm := m.(type) {
	case *allMatcher:
		return c.add(fastNode{kind: fastOpConst, boolVal: true}), true
	case *ipMatcher:
		if ip4 := hm.IP.To4(); ip4 != nil {
			var target [4]byte
			copy(target[:], ip4)
			return c.add(fastNode{kind: fastOpIPv4, ip4: target}), true
		}
		if len(hm.IP) == 16 {
			var target [16]byte
			copy(target[:], hm.IP)
			return c.add(fastNode{kind: fastOpIPv6, ip6: target}), true
		}
		return c.add(fastNode{kind: fastOpHostMatcher, matcher: hm}), true
	case *cidrMatcher:
		ones, bits := hm.IPNet.Mask.Size()
		if bits == 32 {
			if ip4 := hm.IPNet.IP.To4(); ip4 != nil {
				var mask4 uint32
				if ones > 0 {
					mask4 = ^uint32(0) << (32 - ones)
				}
				net4 := binary.BigEndian.Uint32(ip4) & mask4
				return c.add(fastNode{kind: fastOpCIDR4, net4: net4, mask4: mask4}), true
			}
		} else if bits == 128 && len(hm.IPNet.IP) == 16 {
			prefix := netip.PrefixFrom(netip.AddrFrom16([16]byte(hm.IPNet.IP)), ones).Masked()
			return c.add(fastNode{kind: fastOpCIDR6, prefix6: prefix}), true
		}
		return c.add(fastNode{kind: fastOpHostMatcher, matcher: hm}), true
	case *domainMatcher:
		switch hm.Mode {
		case domainMatchExact:
			return c.add(fastNode{kind: fastOpDomainExact, strVal: hm.Pattern, matcher: hm}), true
		case domainMatchSuffix:
			return c.add(fastNode{kind: fastOpDomainSuffix, strVal: hm.Pattern, matcher: hm}), true
		default:
			c.cheap = false
			return c.add(fastNode{kind: fastOpHostMatcher, matcher: hm}), true
		}
	default:
		c.cheap = false
		return c.add(fastNode{kind: fastOpHostMatcher, matcher: m}), true
	}
}

func (c *fastCompiler) compileStringCmp(field fastField, op, lit string) (int32, bool) {
	if op != "==" && op != "!=" {
		return 0, false
	}
	eq := op == "=="
	switch field {
	case fastFieldProto:
		switch lit {
		case "tcp":
			if eq {
				return c.add(fastNode{kind: fastOpProtoEq, proto: ProtocolTCP}), true
			}
			return c.add(fastNode{kind: fastOpProtoNe, proto: ProtocolTCP}), true
		case "udp":
			if eq {
				return c.add(fastNode{kind: fastOpProtoEq, proto: ProtocolUDP}), true
			}
			return c.add(fastNode{kind: fastOpProtoNe, proto: ProtocolUDP}), true
		case "tcp+udp":
			if eq {
				return c.add(fastNode{kind: fastOpProtoEq, proto: ProtocolBoth}), true
			}
			return c.add(fastNode{kind: fastOpProtoNe, proto: ProtocolBoth}), true
		default:
			if eq {
				return c.add(fastNode{kind: fastOpProtoStrEq, strVal: lit}), true
			}
			return c.add(fastNode{kind: fastOpProtoStrNe, strVal: lit}), true
		}
	case fastFieldDstHost:
		if eq {
			return c.add(fastNode{kind: fastOpHostEq, strVal: lit}), true
		}
		return c.add(fastNode{kind: fastOpHostNe, strVal: lit}), true
	case fastFieldAuthID:
		if eq {
			return c.add(fastNode{kind: fastOpAuthEq, strVal: lit}), true
		}
		return c.add(fastNode{kind: fastOpAuthNe, strVal: lit}), true
	default:
		return 0, false
	}
}

func (c *fastCompiler) compilePortCmp(op string, val int) (int32, bool) {
	switch op {
	case "==":
		return c.add(fastNode{kind: fastOpPortEq, intVal: val}), true
	case "!=":
		return c.add(fastNode{kind: fastOpPortNe, intVal: val}), true
	case "<":
		return c.add(fastNode{kind: fastOpPortLt, intVal: val}), true
	case "<=":
		return c.add(fastNode{kind: fastOpPortLe, intVal: val}), true
	case ">":
		return c.add(fastNode{kind: fastOpPortGt, intVal: val}), true
	case ">=":
		return c.add(fastNode{kind: fastOpPortGe, intVal: val}), true
	default:
		return 0, false
	}
}

func (c *fastCompiler) compileNode(node ast.Node) (int32, bool) {
	switch n := node.(type) {
	case *ast.BoolNode:
		return c.add(fastNode{kind: fastOpConst, boolVal: n.Value}), true
	case *ast.UnaryNode:
		if n.Operator == "!" || n.Operator == "not" {
			inner, ok := c.compileNode(n.Node)
			if !ok {
				return 0, false
			}
			return c.add(fastNode{kind: fastOpNot, left: inner}), true
		}
		return 0, false
	case *ast.BinaryNode:
		switch n.Operator {
		case "&&", "and":
			l, ok1 := c.compileNode(n.Left)
			r, ok2 := c.compileNode(n.Right)
			if !ok1 || !ok2 {
				return 0, false
			}
			return c.add(fastNode{kind: fastOpAnd, left: l, right: r}), true
		case "||", "or":
			l, ok1 := c.compileNode(n.Left)
			r, ok2 := c.compileNode(n.Right)
			if !ok1 || !ok2 {
				return 0, false
			}
			return c.add(fastNode{kind: fastOpOr, left: l, right: r}), true
		case "==", "!=", "<", "<=", ">", ">=":
			if lf := classifyFastField(n.Left); lf != fastFieldNone {
				if lf == fastFieldDstPort {
					if rv, ok := n.Right.(*ast.IntegerNode); ok {
						return c.compilePortCmp(n.Operator, rv.Value)
					}
				} else if rs, ok := n.Right.(*ast.StringNode); ok {
					return c.compileStringCmp(lf, n.Operator, rs.Value)
				}
			}
			if rf := classifyFastField(n.Right); rf != fastFieldNone {
				flipped := flipComparisonOp(n.Operator)
				if rf == fastFieldDstPort {
					if lv, ok := n.Left.(*ast.IntegerNode); ok {
						return c.compilePortCmp(flipped, lv.Value)
					}
				} else if ls, ok := n.Left.(*ast.StringNode); ok {
					return c.compileStringCmp(rf, flipped, ls.Value)
				}
			}
			return 0, false
		case "in":
			if classifyFastField(n.Left) == fastFieldDstPort {
				if rng, ok := n.Right.(*ast.BinaryNode); ok && rng.Operator == ".." {
					lo, ok1 := rng.Left.(*ast.IntegerNode)
					hi, ok2 := rng.Right.(*ast.IntegerNode)
					if ok1 && ok2 {
						return c.add(fastNode{kind: fastOpPortRange, intVal: lo.Value, intVal2: hi.Value}), true
					}
				}
			}
			return 0, false
		default:
			return 0, false
		}
	case *ast.CallNode:
		ident, ok := n.Callee.(*ast.IdentifierNode)
		if !ok || findMatcherFunc(ident.Value) == nil || len(n.Arguments) != 2 {
			return 0, false
		}
		cn, ok := n.Arguments[0].(*ast.ConstantNode)
		if !ok {
			return 0, false
		}
		cm, ok := cn.Value.(*compiledMatcher)
		if !ok {
			return 0, false
		}
		envIdent, ok := n.Arguments[1].(*ast.IdentifierNode)
		if !ok || envIdent.Value != "$env" {
			return 0, false
		}
		return c.compileHostMatcher(cm.Matcher)
	default:
		return 0, false
	}
}

// compileFastProgram attempts to lower a patched expr AST node into a native
// allocation-free evaluator. The second return value reports whether the
// program is cheap enough to run without consulting the match cache.
func compileFastProgram(node ast.Node) (*fastProgram, bool) {
	fc := fastCompiler{cheap: true}
	root, ok := fc.compileNode(node)
	if !ok {
		return nil, false
	}
	return &fastProgram{
		nodes: fc.nodes,
		root:  root,
	}, fc.cheap
}

type shardedLRUCache[V any] struct {
	shards []*lru.Cache[matchCacheKey, V]
	mask   uint64
}

func newShardedLRUCache[V any](size int) (*shardedLRUCache[V], error) {
	numShards := 1
	if size >= aclCacheShards*2 {
		numShards = aclCacheShards
	}
	perShard := (size + numShards - 1) / numShards
	if size <= 0 {
		perShard = size // let lru.New return its standard error
	}
	shards := make([]*lru.Cache[matchCacheKey, V], numShards)
	for i := range shards {
		c, err := lru.New[matchCacheKey, V](perShard)
		if err != nil {
			return nil, err
		}
		shards[i] = c
	}
	return &shardedLRUCache[V]{
		shards: shards,
		mask:   uint64(numShards - 1),
	}, nil
}

func hashMatchCacheKey(k *matchCacheKey) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	h ^= uint64(k.Proto)
	h *= prime64
	h ^= uint64(k.Port)
	h *= prime64
	for i := 0; i < len(k.Host); i++ {
		h ^= uint64(k.Host[i])
		h *= prime64
	}
	if k.IPv4.IsValid() {
		if k.IPv4.Is4() {
			a := k.IPv4.As4()
			h ^= uint64(binary.LittleEndian.Uint32(a[:]))
			h *= prime64
		} else {
			a := k.IPv4.As16()
			h ^= binary.LittleEndian.Uint64(a[:8])
			h *= prime64
			h ^= binary.LittleEndian.Uint64(a[8:])
			h *= prime64
		}
	}
	if k.IPv6.IsValid() {
		a := k.IPv6.As16()
		h ^= binary.LittleEndian.Uint64(a[:8])
		h *= prime64
		h ^= binary.LittleEndian.Uint64(a[8:])
		h *= prime64
	}
	if k.AuthID != "" {
		for i := 0; i < len(k.AuthID); i++ {
			h ^= uint64(k.AuthID[i])
			h *= prime64
		}
	}
	if k.ClientIP.IsValid() {
		a := k.ClientIP.As16()
		h ^= binary.LittleEndian.Uint64(a[:8])
		h *= prime64
		h ^= binary.LittleEndian.Uint64(a[8:])
		h *= prime64
	}
	if k.ClientPort != 0 {
		h ^= uint64(k.ClientPort)
		h *= prime64
	}
	return h
}

func (c *shardedLRUCache[V]) Get(key matchCacheKey) (V, bool) {
	if c.mask == 0 {
		return c.shards[0].Get(key)
	}
	return c.shards[hashMatchCacheKey(&key)&c.mask].Get(key)
}

func (c *shardedLRUCache[V]) Add(key matchCacheKey, value V) {
	if c.mask == 0 {
		c.shards[0].Add(key, value)
		return
	}
	c.shards[hashMatchCacheKey(&key)&c.mask].Add(key, value)
}
