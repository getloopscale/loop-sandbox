package firecracker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/egress"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// A sandbox network, when the driver has one, is this per VM:
//
//   - a network namespace of its own, which the jailer puts the VM's firecracker
//     process in. It holds a loopback and one tap device, and nothing else: no
//     route out, no forwarding.
//   - the tap, owned by the VM's uid. The guest is guestAddr and the host side of
//     the tap is gatewayAddr, in a /30.
//   - a firewall in the namespace that redirects every TCP connection of the guest
//     to the VM's egress proxy, lets UDP reach only the DNS relay, and drops the
//     rest, IPv6 included.
//   - the proxy and the DNS relay, whose sockets the driver opens inside the
//     namespace. The proxy judges each connection by the sandbox's rules and the
//     platform ranges (metadata, private, loopback, link-local), then dials it
//     from the driver's own namespace. Nothing from the guest is ever routed.
//
// Every VM has the same addresses, each in its own namespace, so a snapshot
// restores into any VM's home and no sandbox has a route to another.
// defaultNetworkDNS is the resolver of a sandbox when the operator names none.
const defaultNetworkDNS = "8.8.8.8"

const (
	tapName         = "tap0"
	guestIface      = "eth0"
	guestMAC        = "06:00:ac:10:00:02"
	proxyPort       = 15001
	dnsPort         = 53
	maxDenials      = 1000
	dnsRelayTimeout = 5 * time.Second
)

var (
	gatewayAddr = netip.MustParseAddr("172.16.0.1")
	guestAddr   = netip.MustParseAddr("172.16.0.2")
	netmask30   = []byte{255, 255, 255, 252}
)

// guestNetArgs is what the guest agent reads from the kernel command line to
// configure its interface and resolver.
var guestNetArgs = fmt.Sprintf(" lsb.net=%s/30,%s lsb.dns=%s", guestAddr, gatewayAddr, gatewayAddr)

// vmNet is the network of one VM.
type vmNet struct {
	nsPath string
	proxyL net.Listener
	dnsL   net.PacketConn
	proxy  *egress.Proxy

	mu      sync.Mutex
	policy  runtime.NetworkPolicy
	denials []runtime.NetworkDenial
}

// networkEnabled reports whether VMs get a network.
func (d *Driver) networkEnabled() bool { return len(d.cfg.NetworkDNS) > 0 }

// CapabilityEnabled implements runtime.CapabilityGate: the network capability
// depends on the configuration.
func (d *Driver) CapabilityEnabled(c runtime.Capability) bool {
	if c == runtime.CapNetwork {
		return d.networkEnabled()
	}
	return true
}

var _ runtime.CapabilityGate = (*Driver)(nil)
var _ runtime.NetworkDriver = (*Driver)(nil)

// prepareNetwork checks the network configuration at New.
func (d *Driver) prepareNetwork() error {
	if !d.jailed() {
		return errors.New("firecracker: a sandbox network needs the jailer (LOOPSANDBOX_FC_JAILER): it puts each VM in its own network namespace")
	}
	for _, s := range d.cfg.NetworkDNS {
		a, err := netip.ParseAddr(s)
		if err != nil || !a.Is4() {
			return fmt.Errorf("firecracker: sandbox DNS resolver %q is not an IPv4 address", s)
		}
		if ok, reason := d.platform.AllowedIP(a); !ok {
			return fmt.Errorf("firecracker: sandbox DNS resolver %s is refused by the egress policy (%s)", a, reason)
		}
	}
	if err := os.MkdirAll(d.netnsDir(), 0o700); err != nil {
		return err
	}
	return nil
}

func (d *Driver) netnsDir() string { return filepath.Join(d.cfg.StateDir, "netns") }

// setPolicy replaces the rules the proxy applies to new connections.
func (n *vmNet) setPolicy(p runtime.NetworkPolicy) error {
	rules, err := egress.ParseRules(p.AllowOut, p.DenyOut)
	if err != nil {
		return fmt.Errorf("%w: %v", runtime.ErrInvalidRequest, err)
	}
	n.mu.Lock()
	n.policy = runtime.NetworkPolicy{AllowOut: append([]string(nil), p.AllowOut...), DenyOut: append([]string(nil), p.DenyOut...)}
	n.mu.Unlock()
	n.proxy.SetRules(rules)
	return nil
}

func (n *vmNet) currentPolicy() runtime.NetworkPolicy {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.policy
}

func (n *vmNet) recordDenial(dn egress.Denial) {
	rec := runtime.NetworkDenial{Time: time.Now().UTC(), Host: dn.Host, Reason: dn.Reason}
	if dn.Destination.IsValid() {
		rec.Destination = dn.Destination.String()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.denials) == maxDenials {
		n.denials = append(n.denials[:0], n.denials[1:]...)
	}
	n.denials = append(n.denials, rec)
}

// relayDNS forwards each query the guest sends to the gateway to server, and the
// answer back, until l is closed.
func relayDNS(l net.PacketConn, server netip.AddrPort) {
	buf := make([]byte, 65535)
	for {
		n, from, err := l.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		query := append([]byte(nil), buf[:n]...)
		go func() {
			up, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(server))
			if err != nil {
				return
			}
			defer func() { _ = up.Close() }()
			_ = up.SetDeadline(time.Now().Add(dnsRelayTimeout))
			if _, err := up.Write(query); err != nil {
				return
			}
			answer := make([]byte, 65535)
			m, err := up.Read(answer)
			if err != nil {
				return
			}
			_, _ = l.WriteTo(answer[:m], from)
		}()
	}
}

// UpdateNetwork implements runtime.NetworkDriver.
func (d *Driver) UpdateNetwork(_ context.Context, id runtime.SandboxID, policy runtime.NetworkPolicy) error {
	v, err := d.lookup(id)
	if err != nil {
		return err
	}
	if v.net == nil {
		return runtime.ErrNoNetwork
	}
	return v.net.setPolicy(policy)
}

// NetworkDenials implements runtime.NetworkDriver.
func (d *Driver) NetworkDenials(_ context.Context, id runtime.SandboxID, limit int) ([]runtime.NetworkDenial, error) {
	v, err := d.lookup(id)
	if err != nil {
		return nil, err
	}
	if v.net == nil {
		return nil, runtime.ErrNoNetwork
	}
	v.net.mu.Lock()
	defer v.net.mu.Unlock()
	from := 0
	if limit > 0 && len(v.net.denials) > limit {
		from = len(v.net.denials) - limit
	}
	return append([]runtime.NetworkDenial(nil), v.net.denials[from:]...), nil
}

// close stops the proxy and the relay and removes the namespace. The tap and the
// firewall go with the namespace once the VM's process is gone.
func (n *vmNet) close() {
	if n.proxyL != nil {
		_ = n.proxyL.Close()
	}
	if n.dnsL != nil {
		_ = n.dnsL.Close()
	}
	if n.nsPath != "" {
		unpinNetns(n.nsPath)
	}
}
