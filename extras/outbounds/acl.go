package outbounds

import (
	"errors"
	"net"
	"strings"

	"github.com/apernet/hysteria/extras/v2/outbounds/acl"
)

const (
	aclCacheSize = 1024
)

var errRejected = errors.New("rejected")

// aclEngine is a PluggableOutbound that dispatches connections to different
// outbounds based on ACL rules.
// There are 3 built-in outbounds:
// - direct: directOutbound, auto mode
// - reject: reject the connection
// - default: first outbound in the list, or if the list is empty, equal to direct
// If the user-defined outbounds contain any of the above names, they will
// override the built-in outbounds.
type aclEngine struct {
	RuleSet acl.CompiledRuleSet[PluggableOutbound]
	Default PluggableOutbound
}

type OutboundEntry struct {
	Name     string
	Outbound PluggableOutbound
}

// NewACLEngine creates an ACL engine from expr-based rules.
func NewACLEngine(rules []acl.Rule, outbounds []OutboundEntry, geoLoader acl.GeoLoader) (PluggableOutbound, error) {
	obMap := outboundsToMap(outbounds)
	rs, err := acl.Compile[PluggableOutbound](rules, obMap, aclCacheSize, geoLoader)
	if err != nil {
		return nil, err
	}
	return &aclEngine{rs, obMap["default"]}, nil
}

func outboundsToMap(outbounds []OutboundEntry) map[string]PluggableOutbound {
	obMap := make(map[string]PluggableOutbound)
	for _, ob := range outbounds {
		obMap[strings.ToLower(ob.Name)] = ob.Outbound
	}
	// Add built-in outbounds if not overridden
	if _, ok := obMap["direct"]; !ok {
		obMap["direct"] = NewDirectOutboundSimple(DirectOutboundModeAuto)
	}
	if _, ok := obMap["reject"]; !ok {
		obMap["reject"] = &aclRejectOutbound{}
	}
	if _, ok := obMap["default"]; !ok {
		if len(outbounds) > 0 {
			obMap["default"] = outbounds[0].Outbound
		} else {
			obMap["default"] = obMap["direct"]
		}
	}
	return obMap
}

func (a *aclEngine) handle(reqAddr *AddrEx, proto acl.Protocol) PluggableOutbound {
	return a.handleWithResolver(reqAddr, proto, nil, false)
}

func (a *aclEngine) handleWithResolver(reqAddr *AddrEx, proto acl.Protocol, resolve func(*AddrEx), alwaysResolveAllowed bool) PluggableOutbound {
	req := acl.Request{
		Proto: proto,
		Host:  reqAddr.Host,
		Port:  reqAddr.Port,
	}
	if reqAddr.ResolveInfo != nil {
		req.IPv4 = reqAddr.ResolveInfo.IPv4
		req.IPv6 = reqAddr.ResolveInfo.IPv6
	}
	if reqAddr.Info != nil {
		req.AuthID = reqAddr.Info.AuthID
		req.ClientAddr = reqAddr.Info.ClientAddr
	}
	var ob PluggableOutbound
	var hijackIP net.IP
	if resolve != nil && reqAddr.ResolveInfo == nil {
		if lazyRS, ok := a.RuleSet.(acl.LazyResolverRuleSet[PluggableOutbound]); ok {
			ob, hijackIP = lazyRS.MatchWithResolver(&req, func() (net.IP, net.IP) {
				resolve(reqAddr)
				if reqAddr.ResolveInfo != nil {
					return reqAddr.ResolveInfo.IPv4, reqAddr.ResolveInfo.IPv6
				}
				return nil, nil
			})
		} else {
			resolve(reqAddr)
			if reqAddr.ResolveInfo != nil {
				req.IPv4 = reqAddr.ResolveInfo.IPv4
				req.IPv6 = reqAddr.ResolveInfo.IPv6
			}
			ob, hijackIP = a.RuleSet.Match(&req)
		}
	} else {
		ob, hijackIP = a.RuleSet.Match(&req)
	}
	if ob == nil {
		// No match, use default outbound
		ob = a.Default
	}
	if hijackIP != nil {
		// We must rewrite both Host & ResolveInfo,
		// as some outbounds only care about Host.
		reqAddr.Host = hijackIP.String()
		if ip4 := hijackIP.To4(); ip4 != nil {
			reqAddr.ResolveInfo = &ResolveInfo{IPv4: ip4}
		} else {
			reqAddr.ResolveInfo = &ResolveInfo{IPv6: hijackIP}
		}
		return ob
	}
	if alwaysResolveAllowed && resolve != nil && reqAddr.ResolveInfo == nil {
		if _, isReject := ob.(*aclRejectOutbound); !isReject {
			resolve(reqAddr)
		}
	}
	return ob
}

func (a *aclEngine) tcpWithResolver(reqAddr *AddrEx, resolve func(*AddrEx), alwaysResolveAllowed bool) (net.Conn, error) {
	ob := a.handleWithResolver(reqAddr, acl.ProtocolTCP, resolve, alwaysResolveAllowed)
	return ob.TCP(reqAddr)
}

func (a *aclEngine) udpWithResolver(reqAddr *AddrEx, resolve func(*AddrEx), alwaysResolveAllowed bool) (UDPConn, error) {
	ob := a.handleWithResolver(reqAddr, acl.ProtocolUDP, resolve, alwaysResolveAllowed)
	return ob.UDP(reqAddr)
}

func (a *aclEngine) checkUDPWithResolver(reqAddr *AddrEx, resolve func(*AddrEx)) error {
	ob := a.handleWithResolver(reqAddr, acl.ProtocolUDP, resolve, false)
	return ob.CheckUDP(reqAddr)
}

func (a *aclEngine) TCP(reqAddr *AddrEx) (net.Conn, error) {
	ob := a.handle(reqAddr, acl.ProtocolTCP)
	return ob.TCP(reqAddr)
}

func (a *aclEngine) UDP(reqAddr *AddrEx) (UDPConn, error) {
	ob := a.handle(reqAddr, acl.ProtocolUDP)
	return ob.UDP(reqAddr)
}

func (a *aclEngine) CheckUDP(reqAddr *AddrEx) error {
	ob := a.handle(reqAddr, acl.ProtocolUDP)
	return ob.CheckUDP(reqAddr)
}

type aclRejectOutbound struct{}

func (a *aclRejectOutbound) TCP(reqAddr *AddrEx) (net.Conn, error) {
	return nil, errRejected
}

func (a *aclRejectOutbound) UDP(reqAddr *AddrEx) (UDPConn, error) {
	return nil, errRejected
}

func (a *aclRejectOutbound) CheckUDP(reqAddr *AddrEx) error {
	return errRejected
}
