package outbounds

import "net"

// systemResolver is a PluggableOutbound DNS resolver that resolves hostnames
// using the default system DNS server.
// Outbounds typically don't require a resolver, as they can do DNS resolution
// themselves. However, when using ACL, it's necessary to place a resolver in
// front of it in the pipeline (for IP rules to work on domain requests).
type systemResolver struct {
	Next PluggableOutbound
	acl  *aclEngine
}

func NewSystemResolver(next PluggableOutbound) PluggableOutbound {
	aclOb, _ := next.(*aclEngine)
	return &systemResolver{
		Next: next,
		acl:  aclOb,
	}
}

func resolveHostSystem(reqAddr *AddrEx) {
	if reqAddr.ResolveInfo != nil {
		return
	}
	if tryParseIP(reqAddr) {
		return
	}
	ips, err := net.LookupIP(reqAddr.Host)
	if err != nil {
		reqAddr.ResolveInfo = &ResolveInfo{Err: err}
		return
	}
	info := &ResolveInfo{}
	info.IPv4, info.IPv6 = splitIPv4IPv6(ips)
	reqAddr.ResolveInfo = info
}

func (r *systemResolver) resolve(reqAddr *AddrEx) {
	resolveHostSystem(reqAddr)
}

func (r *systemResolver) TCP(reqAddr *AddrEx) (net.Conn, error) {
	if r.acl != nil {
		return r.acl.tcpWithResolver(reqAddr, resolveHostSystem, false)
	}
	r.resolve(reqAddr)
	return r.Next.TCP(reqAddr)
}

func (r *systemResolver) UDP(reqAddr *AddrEx) (UDPConn, error) {
	if r.acl != nil {
		return r.acl.udpWithResolver(reqAddr, resolveHostSystem, false)
	}
	r.resolve(reqAddr)
	return r.Next.UDP(reqAddr)
}

func (r *systemResolver) CheckUDP(reqAddr *AddrEx) error {
	if r.acl != nil {
		return r.acl.checkUDPWithResolver(reqAddr, resolveHostSystem)
	}
	r.resolve(reqAddr)
	return r.Next.CheckUDP(reqAddr)
}
