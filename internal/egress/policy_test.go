package egress

import (
	"net/netip"
	"testing"
)

func TestBlockReason(t *testing.T) {
	allow := []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("fd12::/16")}
	tests := []struct {
		addr string
		ok   bool
	}{
		{"1.1.1.1", true},
		{"100.63.255.255", true},
		{"100.128.0.1", true},
		{"172.32.0.1", true},
		{"223.255.255.255", true},
		{"2606:4700:4700::1111", true},
		{"2001:4860:4860::8888", true},

		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"10.0.0.1", false},
		{"100.64.0.1", false},
		{"100.100.100.200", false},
		{"127.0.0.1", false},
		{"127.8.8.8", false},
		{"168.63.129.16", false},
		{"169.254.169.254", false},
		{"172.16.0.1", false},
		{"172.31.255.255", false},
		{"192.0.0.192", false},
		{"192.0.2.1", false},
		{"192.168.1.1", false},
		{"198.19.0.1", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"239.255.255.250", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},

		{"::", false},
		{"::1", false},
		{"::7f00:1", false}, // IPv4-compatible
		{"100::1", false},
		{"fc00::1", false},
		{"fd00:ec2::254", false},
		{"fe80::1", false},
		{"fe80::1%eth0", false},
		{"2606:4700:4700::1111%eth0", false},
		{"fec0::1", false},
		{"ff02::1", false},
		{"2001:2::1", false},
		{"2001:db8::1", false},
		{"3fff::1", false},

		{"::ffff:1.1.1.1", true},
		{"::ffff:127.0.0.1", false},
		{"::ffff:169.254.169.254", false},
		{"64:ff9b::1.1.1.1", true},
		{"64:ff9b::169.254.169.254", false},
		{"64:ff9b:1::1.1.1.1", false},
		{"64:ff9b:1::10.0.0.1", false},
		{"2002:101:101::1", true},
		{"2002:7f00:1::1", false},
		{"2001:0:101:101::fefe:fefe", true},  // server and client 1.1.1.1
		{"2001:0:101:101::f5ff:fffe", false}, // client 10.0.0.1
		{"2001:0:a00:1::fefe:fefe", false},   // server 10.0.0.1

		{"10.1.2.3", true},
		{"10.2.0.1", false},
		{"::ffff:10.1.2.3", true},
		{"64:ff9b::10.1.2.3", true},
		{"fd12::1", true},
	}
	for _, tt := range tests {
		reason := blockReason(netip.MustParseAddr(tt.addr), allow)
		if (reason == "") != tt.ok {
			t.Errorf("%s: reason %q, want permitted=%v", tt.addr, reason, tt.ok)
		}
	}
}
