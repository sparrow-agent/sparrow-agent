package agenttool

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"testing"
)

func TestFetchRestrictedAddresses(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.0.1", "100.100.100.200", "169.254.169.254", "0.0.0.0", "[::]", "[::1]", "[::ffff:127.0.0.1]", "[fd00::1]", "[fe80::1]", "[64:ff9b::7f00:1]"} {
		raw := "https://" + host
		if _, err := normalizeFetchURL(raw); err == nil {
			t.Error(host)
		}
		req := &http.Request{URL: mustParse(t, raw)}
		if err := newWebFetchClient().CheckRedirect(req, []*http.Request{req}); err == nil {
			t.Error(host)
		}
	}
}
func TestFetchDialValidatedAddressesOnly(t *testing.T) {
	public := netip.MustParseAddr("8.8.8.8")
	private := netip.MustParseAddr("::ffff:10.0.0.1")
	calls := 0
	var targets []string
	sentinel := errors.New("stub dial")
	d := fetchDialer{
		lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			calls++
			switch calls {
			case 1:
				return []netip.Addr{public}, nil
			case 2:
				return []netip.Addr{private}, nil
			default:
				return []netip.Addr{public, private}, nil
			}
		},
		dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			targets = append(targets, addr)
			return nil, sentinel
		},
	}
	for i := range 3 {
		_, err := d.DialContext(t.Context(), "tcp", "example.org:443")
		if err == nil || (i == 0) != errors.Is(err, sentinel) {
			t.Fatal(i, err)
		}
	}
	if calls != 3 || len(targets) != 1 || targets[0] != "8.8.8.8:443" {
		t.Fatal(calls, targets)
	}
	if !publicFetchIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatal("public IPv6 rejected")
	}
}
