//go:build linux

package main

import "testing"

func TestParseGuestNetReadsTheAddressGatewayAndResolver(t *testing.T) {
	gn, ok, err := parseGuestNet("console=ttyS0 init=/usr/bin/lsb-agent lsb.net=172.16.0.2/30,172.16.0.1 lsb.dns=172.16.0.1")
	if err != nil || !ok {
		t.Fatalf("parseGuestNet = %v, %v", ok, err)
	}
	if gn.prefix.String() != "172.16.0.2/30" || gn.gateway.String() != "172.16.0.1" || gn.dns.String() != "172.16.0.1" {
		t.Errorf("parsed %+v", gn)
	}
}

func TestParseGuestNetWithoutLsbNetMeansNoNetwork(t *testing.T) {
	if _, ok, err := parseGuestNet("console=ttyS0 lsb.rw"); ok || err != nil {
		t.Errorf("parseGuestNet = %v, %v; want no network and no error", ok, err)
	}
}

func TestParseGuestNetRefusesAMalformedValue(t *testing.T) {
	for _, line := range []string{"lsb.net=172.16.0.2/30", "lsb.net=nope,172.16.0.1", "lsb.net=172.16.0.2/30,x", "lsb.net=172.16.0.2/30,172.16.0.1 lsb.dns=x"} {
		if _, _, err := parseGuestNet(line); err == nil {
			t.Errorf("%q parsed without error", line)
		}
	}
}
