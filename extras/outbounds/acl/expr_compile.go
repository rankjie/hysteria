package acl

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

// Rule is a single ACL rule.
type Rule struct {
	Outbound string // Name of the outbound to use when the rule matches
	Match    string // Boolean expr expression. Empty means always match.
	Hijack   string // Optional IP address to redirect the request to
	Source   string // Where the rule came from, used in error messages (e.g. "line 3", "rules[2]")
}

type CompiledRuleSet[O Outbound] interface {
	// Match returns the outbound of the first matching rule and its hijack
	// address (nil if none). If no rule matches, it returns the zero value of O.
	Match(req *Request) (O, net.IP)
}

// LazyResolverRuleSet is an optional extension implemented by CompiledRuleSet
// values that can defer destination DNS resolution until a rule actually
// inspects destination IP addresses.
type LazyResolverRuleSet[O Outbound] interface {
	MatchWithResolver(req *Request, resolve func() (ipv4, ipv6 net.IP)) (O, net.IP)
}

type compiledRule[O Outbound] struct {
	Outbound   O
	Program    *vm.Program // nil means always match
	FastMatch  *fastProgram
	Hijack     net.IP
	NeedsDstIP bool
}

type matchResult[O Outbound] struct {
	Outbound O
	Hijack   net.IP
}

type matchCacheKey struct {
	Proto      Protocol
	Host       string
	Port       uint16
	IPv4       netip.Addr
	IPv6       netip.Addr
	AuthID     string
	ClientIP   netip.Addr
	ClientPort uint16
}

type compiledRuleSetImpl[O Outbound] struct {
	Rules       []compiledRule[O]
	Fields      keyFields // Optional fields included in the cache key
	Cache       *shardedLRUCache[matchResult[O]]
	VMPool      sync.Pool
	allFast     bool
	firstIPRule int // Index of first rule with NeedsDstIP, or -1 if none
}

func ipToAddr(ip net.IP) netip.Addr {
	a, _ := netip.AddrFromSlice(ip)
	return a.Unmap()
}

func (s *compiledRuleSetImpl[O]) Match(req *Request) (O, net.IP) {
	return s.MatchWithResolver(req, nil)
}

func (s *compiledRuleSetImpl[O]) MatchWithResolver(req *Request, resolve func() (net.IP, net.IP)) (O, net.IP) {
	host := normalizeHost(req.Host)
	ipv4, ipv6 := req.IPv4, req.IPv6

	if s.allFast {
		resolved := false
		for i := range s.Rules {
			rule := &s.Rules[i]
			if rule.NeedsDstIP && !resolved && ipv4 == nil && ipv6 == nil && resolve != nil {
				ipv4, ipv6 = resolve()
				resolved = true
			}
			if rule.FastMatch == nil || rule.FastMatch.eval(req, host, ipv4, ipv6) {
				return rule.Outbound, rule.Hijack
			}
		}
		var zero O
		return zero, nil
	}

	var clientIP netip.Addr
	var clientPort uint16
	if s.Fields&(keyClientIP|keyClientPort) != 0 {
		clientIP, clientPort = clientAddrPort(req.ClientAddr)
	}

	// Defer DNS resolution when leading rules do not inspect destination IPs.
	if resolve != nil && ipv4 == nil && ipv6 == nil && s.firstIPRule >= 0 {
		if s.firstIPRule > 0 {
			if res, matched := s.matchSlice(s.Rules[:s.firstIPRule], req, host, ipv4, ipv6, clientIP, clientPort); matched {
				return res.Outbound, res.Hijack
			}
		}
		ipv4, ipv6 = resolve()
	}

	key := matchCacheKey{
		Proto: req.Proto,
		Host:  host,
		Port:  req.Port,
		IPv4:  ipToAddr(ipv4),
		IPv6:  ipToAddr(ipv6),
	}
	if s.Fields&keyAuthID != 0 {
		key.AuthID = req.AuthID
	}
	if s.Fields&keyClientIP != 0 {
		key.ClientIP = clientIP
	}
	if s.Fields&keyClientPort != 0 {
		key.ClientPort = clientPort
	}
	if result, ok := s.Cache.Get(key); ok {
		return result.Outbound, result.Hijack
	}

	result, _ := s.matchSlice(s.Rules, req, host, ipv4, ipv6, clientIP, clientPort)
	// No match should also be cached
	s.Cache.Add(key, result)
	return result.Outbound, result.Hijack
}

func (s *compiledRuleSetImpl[O]) matchSlice(rules []compiledRule[O], req *Request, host string, ipv4, ipv6 net.IP, clientIP netip.Addr, clientPort uint16) (matchResult[O], bool) {
	var env *Env
	var machine *vm.VM
	defer func() {
		if machine != nil {
			s.VMPool.Put(machine)
		}
	}()
	for i := range rules {
		rule := &rules[i]
		if rule.FastMatch != nil {
			if !rule.FastMatch.eval(req, host, ipv4, ipv6) {
				continue
			}
		} else if rule.Program != nil {
			if env == nil {
				r := *req
				r.Host = host
				r.IPv4 = ipv4
				r.IPv6 = ipv6
				env = newEnv(&r, clientIP, clientPort)
				machine = s.VMPool.Get().(*vm.VM)
			}
			out, err := machine.Run(rule.Program, env)
			// A runtime error (e.g. a failed conversion in the expression)
			// counts as "no match" for that rule.
			if err != nil || out != true {
				continue
			}
		}
		return matchResult[O]{rule.Outbound, rule.Hijack}, true
	}
	return matchResult[O]{}, false
}

func (s *compiledRuleSetImpl[O]) match(r *Request, clientIP netip.Addr, clientPort uint16) matchResult[O] {
	res, _ := s.matchSlice(s.Rules, r, r.Host, r.IPv4, r.IPv6, clientIP, clientPort)
	return res
}

// Compile compiles rules into a CompiledRuleSet.
// Names in the outbounds map MUST be in all lower case.
// We want on-demand loading of GeoIP/GeoSite databases, so instead of passing the
// databases directly, we use a GeoLoader interface to load them only when needed
// by at least one rule.
func Compile[O Outbound](rules []Rule, outbounds map[string]O,
	cacheSize int, geoLoader GeoLoader,
) (CompiledRuleSet[O], error) {
	table := newMatcherTable(geoLoader)
	baseOpts := append([]expr.Option{
		expr.Env(&Env{}),
		expr.AsBool(),
		// Time-based rules would make match results non-deterministic,
		// which doesn't work with the match cache.
		expr.DisableBuiltin("now"),
		expr.DisableBuiltin("date"),
	}, exprMatcherOptions()...)

	var fields keyFields
	compiledRules := make([]compiledRule[O], len(rules))
	allFast := len(rules) <= maxFastUncachedCnt
	firstIPRule := -1
	for i, rule := range rules {
		outbound, ok := outbounds[strings.ToLower(rule.Outbound)]
		if !ok {
			return nil, &CompilationError{rule.Source, fmt.Sprintf("outbound %s not found", rule.Outbound)}
		}
		var program *vm.Program
		var fastMatch *fastProgram
		needsDstIP := false
		match := strings.TrimSpace(rule.Match)
		if match != "" && match != "true" {
			mv := &matcherVisitor{Table: table}
			uv := &usageVisitor{}
			opts := append(baseOpts[:len(baseOpts):len(baseOpts)], expr.Patch(uv), expr.Patch(mv))
			p, err := expr.Compile(match, opts...)
			if mv.Err != "" {
				return nil, &CompilationError{rule.Source, mv.Err}
			}
			if err != nil {
				return nil, &CompilationError{rule.Source, err.Error()}
			}
			program = p
			fields |= uv.fields()
			needsDstIP = uv.needsDstIP() || mv.NeedsDstIP
			var cheap bool
			fastMatch, cheap = compileFastProgram(p.Node())
			if fastMatch == nil || !cheap {
				allFast = false
			}
		}
		if needsDstIP && firstIPRule == -1 {
			firstIPRule = i
		}
		var hijack net.IP
		if rule.Hijack != "" {
			hijack = net.ParseIP(rule.Hijack)
			if hijack == nil {
				return nil, &CompilationError{rule.Source, fmt.Sprintf("invalid hijack address (must be an IP address): %s", rule.Hijack)}
			}
		}
		compiledRules[i] = compiledRule[O]{
			Outbound:   outbound,
			Program:    program,
			FastMatch:  fastMatch,
			Hijack:     hijack,
			NeedsDstIP: needsDstIP,
		}
	}
	cache, err := newShardedLRUCache[matchResult[O]](cacheSize)
	if err != nil {
		return nil, err
	}
	return &compiledRuleSetImpl[O]{
		Rules:       compiledRules,
		Fields:      fields,
		Cache:       cache,
		VMPool:      sync.Pool{New: func() any { return &vm.VM{} }},
		allFast:     allFast,
		firstIPRule: firstIPRule,
	}, nil
}
