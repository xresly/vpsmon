package main

import (
	"strings"
	"testing"
)

// Synthetic /proc/net/ipv6_route in the shape seen on 56idc-finland:
// an IPv6-primary box whose IPv4 egress is policy-routed (no IPv4
// default in the main table). The kernel lists lo pseudo-default
// entries (metric ffffffff) ahead of the real eth0 default; the
// parser must skip lo and return eth0.
const routeV6Finland = `00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo
00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo
00000000000000000000000000000000 00 00000000000000000000000000000000 00 2a0104f9006b4a8f0002000000000002 00000400 00000009 00000000 00000003 eth0
2a0104f9006b4a8f0000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000400 00000003 00000000 00000000 eth0
`

const routeV6OnlyLoopback = `00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo
00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo
`

const routeV6NoDefault = `2a0104f9006b4a8f0000000000000000 40 00000000000000000000000000000000 00 00000000000000000000000000000000 00000400 00000003 00000000 00000000 eth0
`

const routeV4Eth0 = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	0101A8C0	0003	0	0	100	00000000	0	0	0
eth0	0001A8C0	00000000	0001	0	0	100	00FFFFFF	0	0	0
`

const routeV4OnlyLoopback = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
lo	00000000	00000000	0001	0	0	0	00000000	0	0	0
`

const routeV4NoDefault = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
docker0	000011AC	00000000	0001	0	0	0	0000FFFF	0	0	0
`

func TestParseDefaultRouteV6SkipsLoopback(t *testing.T) {
	if got := parseDefaultRouteV6(strings.NewReader(routeV6Finland)); got != "eth0" {
		t.Errorf("finland-shaped table: got %q, want %q", got, "eth0")
	}
	if got := parseDefaultRouteV6(strings.NewReader(routeV6OnlyLoopback)); got != "" {
		t.Errorf("only lo defaults: got %q, want %q", got, "")
	}
	if got := parseDefaultRouteV6(strings.NewReader(routeV6NoDefault)); got != "" {
		t.Errorf("no default at all: got %q, want %q", got, "")
	}
}

func TestParseDefaultRouteV4(t *testing.T) {
	if got := parseDefaultRouteV4(strings.NewReader(routeV4Eth0)); got != "eth0" {
		t.Errorf("eth0 default: got %q, want %q", got, "eth0")
	}
	if got := parseDefaultRouteV4(strings.NewReader(routeV4OnlyLoopback)); got != "" {
		t.Errorf("only lo default: got %q, want %q", got, "")
	}
	if got := parseDefaultRouteV4(strings.NewReader(routeV4NoDefault)); got != "" {
		t.Errorf("no default at all: got %q, want %q", got, "")
	}
}
