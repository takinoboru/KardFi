package ipsec

import (
	"net"
	"testing"
)

func TestIsFakeIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"198.18.0.1", true},
		{"198.18.1.25", true},
		{"198.19.255.254", true},
		{"198.17.255.255", false},
		{"198.20.0.1", false},
		{"109.237.187.145", false},
		{"127.0.0.1", false},
		{"2001:db8::1", false},
	}
	for _, tc := range cases {
		if got := isFakeIP(net.ParseIP(tc.ip)); got != tc.want {
			t.Errorf("isFakeIP(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}
