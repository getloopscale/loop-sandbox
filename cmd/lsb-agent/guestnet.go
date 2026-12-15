//go:build linux

package main

import (
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// resolvConfCopy holds the resolver the host names. /etc is on the read-only
// rootfs, so the file is bind-mounted over /etc/resolv.conf.
const resolvConfCopy = "/tmp/.lsb-resolv.conf"

// guestNet is what the host asks for on the kernel command line: lsb.net=<addr>/<bits>,<gateway>
// and lsb.dns=<resolver>. Both are absent when the sandbox has no network.
type guestNet struct {
	prefix  netip.Prefix
	gateway netip.Addr
	dns     netip.Addr
}

// parseGuestNet reads lsb.net and lsb.dns from a kernel command line. ok is false
// when lsb.net is absent.
func parseGuestNet(cmdline string) (gn guestNet, ok bool, err error) {
	for _, tok := range strings.Fields(cmdline) {
		key, val, found := strings.Cut(tok, "=")
		if !found {
			continue
		}
		switch key {
		case "lsb.net":
			addr, gw, found := strings.Cut(val, ",")
			if !found {
				return gn, false, fmt.Errorf("lsb.net=%q: want <addr>/<bits>,<gateway>", val)
			}
			if gn.prefix, err = netip.ParsePrefix(addr); err != nil {
				return gn, false, fmt.Errorf("lsb.net address: %w", err)
			}
			if gn.gateway, err = netip.ParseAddr(gw); err != nil {
				return gn, false, fmt.Errorf("lsb.net gateway: %w", err)
			}
			ok = true
		case "lsb.dns":
			if gn.dns, err = netip.ParseAddr(val); err != nil {
				return gn, false, fmt.Errorf("lsb.dns: %w", err)
			}
		}
	}
	return gn, ok, nil
}

// configureGuestNet brings eth0 up with the address and default route the host
// named, and points the resolver at the host's relay. Errors are logged: a guest
// without a network still serves the agent.
func configureGuestNet() {
	b, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return
	}
	gn, ok, err := parseGuestNet(string(b))
	if err != nil {
		log.Printf("lsb-agent: network: %v", err)
		return
	}
	if !ok {
		return
	}
	// PID 1 has no PATH yet.
	ipBin := ""
	for _, p := range []string{"/usr/sbin/ip", "/sbin/ip", "/usr/bin/ip", "/bin/ip"} {
		if _, err := os.Stat(p); err == nil {
			ipBin = p
			break
		}
	}
	if ipBin == "" {
		log.Printf("lsb-agent: network: no ip command in this rootfs; the sandbox stays offline")
		return
	}
	for _, args := range [][]string{
		{"link", "set", "lo", "up"},
		{"addr", "add", gn.prefix.String(), "dev", "eth0"},
		{"link", "set", "eth0", "up"},
		{"route", "add", "default", "via", gn.gateway.String()},
	} {
		if out, err := exec.Command(ipBin, args...).CombinedOutput(); err != nil {
			log.Printf("lsb-agent: network: ip %s: %v: %s", strings.Join(args, " "), err, out)
			return
		}
	}
	if !gn.dns.IsValid() {
		return
	}
	if err := os.WriteFile(resolvConfCopy, []byte("nameserver "+gn.dns.String()+"\n"), 0o644); err != nil {
		log.Printf("lsb-agent: network: write resolver: %v", err)
		return
	}
	if err := syscall.Mount(resolvConfCopy, "/etc/resolv.conf", "", syscall.MS_BIND, ""); err != nil {
		log.Printf("lsb-agent: network: resolver: %v", err)
	}
}
