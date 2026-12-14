package acl

import (
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFastProgramMatchesVM(t *testing.T) {
	obs := map[string]int{
		"r1": 1, "r2": 2, "r3": 3, "r4": 4, "r5": 5, "r6": 6, "r7": 7, "r8": 8, "r9": 9, "r10": 10,
	}
	rules := []Rule{
		{Outbound: "r1", Match: `proto == "udp" && dst.port == 443`},
		{Outbound: "r2", Match: `443 != dst.port && proto == "udp" && 80 == dst.port`},
		{Outbound: "r3", Match: `legacy("127.0.0.1")`},
		{Outbound: "r4", Match: `legacy("0.0.0.0")`},
		{Outbound: "r5", Match: `cidr("10.0.0.0/8") && dst.port in 8000..8999`, Hijack: "1.1.1.1"},
		{Outbound: "r6", Match: `cidr("2606:4700::/44") || legacy("2001:db8::1")`},
		{Outbound: "r7", Match: `suffix("example.com") && dst.port >= 100 && dst.port <= 200`},
		{Outbound: "r8", Match: `domain("政府.中国") || domain("exact.test")`},
		{Outbound: "r9", Match: `!(proto == "udp") && auth.id == "alice" && dst.port > 9000`},
		{Outbound: "r10", Match: `dst.host == "literal.host" && dst.port < 50`},
	}

	rsFast, err := Compile[int](rules, obs, 1024, nil)
	require.NoError(t, err)
	implFast := rsFast.(*compiledRuleSetImpl[int])
	assert.True(t, implFast.allFast, "expected all rules to compile to cheap native fastProgram")
	assert.Equal(t, 2, implFast.firstIPRule)

	// Build a VM-only twin by clearing FastMatch and allFast.
	rsVM, err := Compile[int](rules, obs, 1024, nil)
	require.NoError(t, err)
	implVM := rsVM.(*compiledRuleSetImpl[int])
	implVM.allFast = false
	for i := range implVM.Rules {
		implVM.Rules[i].FastMatch = nil
	}

	v4MappedLoopback := net.ParseIP("127.0.0.1") // 16-byte v4-in-v6 slice
	v4ShortLoopback := net.IP{127, 0, 0, 1}      // 4-byte slice
	v4Zero := net.IP{0, 0, 0, 0}
	v4Ten := net.IP{10, 20, 30, 40}
	v4TenMapped := net.ParseIP("10.20.30.40")
	v6CF := net.ParseIP("2606:4700::1234")
	v6Doc := net.ParseIP("2001:db8::1")
	v4Pub := net.IP{93, 184, 216, 34}

	reqs := []Request{
		{Proto: ProtocolUDP, Host: "google.com", Port: 443},
		{Proto: ProtocolUDP, Host: "google.com", Port: 80},
		{Proto: ProtocolTCP, Host: "google.com", Port: 443, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "localhost", Port: 8080, IPv4: v4MappedLoopback},
		{Proto: ProtocolTCP, Host: "localhost", Port: 8080, IPv4: v4ShortLoopback},
		{Proto: ProtocolTCP, Host: "zero.test", Port: 80, IPv4: v4Zero},
		{Proto: ProtocolTCP, Host: "int.test", Port: 8080, IPv4: v4Ten},
		{Proto: ProtocolTCP, Host: "int.test", Port: 8080, IPv4: v4TenMapped},
		{Proto: ProtocolTCP, Host: "int.test", Port: 7999, IPv4: v4Ten},
		{Proto: ProtocolTCP, Host: "int.test", Port: 9000, IPv4: v4Ten},
		{Proto: ProtocolTCP, Host: "cf.test", Port: 443, IPv6: v6CF},
		{Proto: ProtocolTCP, Host: "doc.test", Port: 443, IPv6: v6Doc},
		{Proto: ProtocolTCP, Host: "sub.EXAMPLE.com.", Port: 150, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "example.com", Port: 100, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "fakeexample.com", Port: 150, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "xn--mxtq1m.xn--fiqs8s", Port: 443, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "EXACT.TEST..", Port: 443, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "other.test", Port: 9001, AuthID: "alice", IPv4: v4Pub},
		{Proto: ProtocolUDP, Host: "other.test", Port: 9001, AuthID: "alice", IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "other.test", Port: 9000, AuthID: "alice", IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "LITERAL.HOST.", Port: 49, IPv4: v4Pub},
		{Proto: ProtocolTCP, Host: "literal.host", Port: 50, IPv4: v4Pub},
	}
	for i := range reqs {
		fastOb, fastHijack := rsFast.Match(&reqs[i])
		vmOb, vmHijack := rsVM.Match(&reqs[i])
		assert.Equal(t, vmOb, fastOb, "case %d outbound mismatch: %+v", i, reqs[i])
		assert.Equal(t, vmHijack, fastHijack, "case %d hijack mismatch: %+v", i, reqs[i])
	}
}

func TestFastProgramProdRulesCompiled(t *testing.T) {
	rules, err := TranslateText(`
reject(all, udp/443)
reject(all, udp/80)
reject(127.0.0.1)
reject(0.0.0.0)
`, "inline")
	require.NoError(t, err)
	rs, err := Compile[int](rules, map[string]int{"reject": 1}, 1024, nil)
	require.NoError(t, err)
	impl := rs.(*compiledRuleSetImpl[int])
	assert.True(t, impl.allFast)
	assert.Equal(t, 2, impl.firstIPRule)
	assert.False(t, impl.Rules[0].NeedsDstIP)
	assert.False(t, impl.Rules[1].NeedsDstIP)
	assert.True(t, impl.Rules[2].NeedsDstIP)
	assert.True(t, impl.Rules[3].NeedsDstIP)
}

func TestMatchWithResolverLazyDNS(t *testing.T) {
	t.Run("allFast ruleset defers DNS past non-IP rules", func(t *testing.T) {
		rules, err := TranslateText(`
reject(all, udp/443)
reject(all, udp/80)
reject(127.0.0.1)
reject(0.0.0.0)
`, "inline")
		require.NoError(t, err)
		rs, err := Compile[int](rules, map[string]int{"reject": 1}, 1024, nil)
		require.NoError(t, err)
		lazy := rs.(LazyResolverRuleSet[int])

		var calls int
		resolver := func() (net.IP, net.IP) {
			calls++
			return net.IP{127, 0, 0, 1}, nil
		}

		// UDP/443 rejects before any IP rule: DNS must not run.
		ob, _ := lazy.MatchWithResolver(&Request{Proto: ProtocolUDP, Host: "quic.example.com", Port: 443}, resolver)
		assert.Equal(t, 1, ob)
		assert.Equal(t, 0, calls)

		// TCP/443 reaches rule 2 (127.0.0.1): DNS must run once and reject.
		ob, _ = lazy.MatchWithResolver(&Request{Proto: ProtocolTCP, Host: "rebind.example.com", Port: 443}, resolver)
		assert.Equal(t, 1, ob)
		assert.Equal(t, 1, calls)

		// Failed DNS returning nil, nil must still only invoke resolver once across multiple IP rules.
		calls = 0
		nxResolver := func() (net.IP, net.IP) {
			calls++
			return nil, nil
		}
		ob, _ = lazy.MatchWithResolver(&Request{Proto: ProtocolTCP, Host: "nx.invalid", Port: 443}, nxResolver)
		assert.Equal(t, 0, ob)
		assert.Equal(t, 1, calls)
	})

	t.Run("cached ruleset with geoip defers DNS past leading rules", func(t *testing.T) {
		rules := []Rule{
			{Outbound: "reject", Match: `proto == "udp" && dst.port == 443`},
			{Outbound: "reject", Match: `suffix("ads.example.com")`},
			{Outbound: "jp", Match: `geoip("jp")`},
		}
		rs, err := Compile[int](rules, map[string]int{"reject": 1, "jp": 2}, 1024, sharedGeoLoader)
		require.NoError(t, err)
		impl := rs.(*compiledRuleSetImpl[int])
		assert.False(t, impl.allFast)
		assert.Equal(t, 2, impl.firstIPRule)

		lazy := rs.(LazyResolverRuleSet[int])
		var calls int
		jpResolver := func() (net.IP, net.IP) {
			calls++
			return net.ParseIP("210.140.92.187"), nil
		}

		ob, _ := lazy.MatchWithResolver(&Request{Proto: ProtocolUDP, Host: "any.test", Port: 443}, jpResolver)
		assert.Equal(t, 1, ob)
		assert.Equal(t, 0, calls)

		ob, _ = lazy.MatchWithResolver(&Request{Proto: ProtocolTCP, Host: "x.ads.example.com", Port: 443}, jpResolver)
		assert.Equal(t, 1, ob)
		assert.Equal(t, 0, calls)

		ob, _ = lazy.MatchWithResolver(&Request{Proto: ProtocolTCP, Host: "jp.example.com", Port: 443}, jpResolver)
		assert.Equal(t, 2, ob)
		assert.Equal(t, 1, calls)
	})
}

func TestShardedLRUCacheConcurrent(t *testing.T) {
	_, err := newShardedLRUCache[int](0)
	assert.Error(t, err)

	rules := []Rule{
		{Outbound: "jp", Match: `geoip("jp")`},
		{Outbound: "alice", Match: `auth.id == "alice"`},
	}
	rs, err := Compile[int](rules, map[string]int{"jp": 1, "alice": 2}, 1024, sharedGeoLoader)
	require.NoError(t, err)

	var wg sync.WaitGroup
	var bad atomic.Int32
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 500 {
				host := "h" + strconv.Itoa((id*31+i)%128) + ".example.com"
				ob, _ := rs.Match(&Request{
					Proto: ProtocolTCP,
					Host:  host,
					Port:  443,
					IPv4:  net.IP{210, 140, 92, 187},
				})
				if ob != 1 {
					bad.Add(1)
				}
				ob, _ = rs.Match(&Request{
					Proto:  ProtocolTCP,
					Host:   host,
					Port:   443,
					IPv4:   net.IP{1, 1, 1, 1},
					AuthID: "alice",
				})
				if ob != 2 {
					bad.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	assert.Zero(t, bad.Load())

	// Also ensure IPv6-broad CIDR matches 4-byte IPv4 slices just like net.IPNet.Contains.
	rsV6, err := Compile[int]([]Rule{{Outbound: "all6", Match: `cidr("::/0")`}}, map[string]int{"all6": 7}, 64, nil)
	require.NoError(t, err)
	ob, _ := rsV6.Match(&Request{Proto: ProtocolTCP, Host: "a", Port: 1, IPv4: net.IP{10, 0, 0, 1}})
	assert.Equal(t, 7, ob)
}

func BenchmarkFastProdMatchParallel(b *testing.B) {
	rules, err := TranslateText(`
reject(all, udp/443)
reject(all, udp/80)
reject(127.0.0.1)
reject(0.0.0.0)
`, "inline")
	if err != nil {
		b.Fatal(err)
	}
	rs, err := Compile[int](rules, map[string]int{"reject": 1}, 1024, nil)
	if err != nil {
		b.Fatal(err)
	}
	clientAddr := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 54321}
	hosts := make([]string, 256)
	ips := make([]net.IP, 256)
	for i := range hosts {
		hosts[i] = "host" + strconv.Itoa(i) + ".example.com"
		ips[i] = net.IP{93, 184, byte(i), 1}
	}
	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(seq.Add(1))
		req := Request{
			Proto:      ProtocolTCP,
			Port:       443,
			AuthID:     "101",
			ClientAddr: clientAddr,
		}
		for pb.Next() {
			idx++
			i := idx & 255
			req.Host = hosts[i]
			req.IPv4 = ips[i]
			rs.Match(&req)
		}
	})
}
