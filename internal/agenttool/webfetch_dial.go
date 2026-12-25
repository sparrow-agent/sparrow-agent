package agenttool

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
)

// Exclude special-use ranges that IsGlobalUnicast still accepts, including
// transition mechanisms that can embed a different IPv4 destination.
var fetchExcluded = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicFetchIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	if ip.Is6() && ip.As16()[0]>>5 != 1 {
		return false
	} // Only 2000::/3 global unicast.
	for _, p := range fetchExcluded {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type fetchDialer struct {
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

// Resolve once per connection. Check the entire answer before trying any
// address, then pass only numeric addresses to the socket dialer. net/http
// retains the original hostname for the HTTP Host and TLS certificate checks.
func (d fetchDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		answers, err := d.lookup(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		// LookupNetIP can represent ordinary A records as mapped addresses.
		for _, ip := range answers {
			ips = append(ips, ip.Unmap())
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("no addresses for webfetch host")
	}
	for _, ip := range ips {
		if !publicFetchIP(ip) {
			return nil, fmt.Errorf("webfetch requires a public address for %q", host)
		}
	}
	for _, ip := range ips {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		conn, dialErr := d.dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		err = dialErr
	}
	return nil, err
}
