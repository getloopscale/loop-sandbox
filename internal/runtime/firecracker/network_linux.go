package firecracker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"

	"github.com/getloopscale/loop-sandbox/internal/egress"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// setupNetwork gives v its namespace, tap, firewall, proxy and DNS relay. The
// policy is the default one until setPolicy changes it.
func (d *Driver) setupNetwork(v *vm) (err error) {
	n := &vmNet{nsPath: filepath.Join(d.netnsDir(), v.jailID)}
	v.net = n
	defer func() {
		if err != nil {
			n.close()
			v.net = nil
		}
	}()
	if err := createNetns(n.nsPath); err != nil {
		return err
	}
	err = inNetns(n.nsPath, func() error {
		if err := setLinkUp("lo"); err != nil {
			return err
		}
		if err := createTap(tapName, v.uid); err != nil {
			return err
		}
		if err := setIPv4(tapName, gatewayAddr, netmask30); err != nil {
			return err
		}
		if err := setLinkUp(tapName); err != nil {
			return err
		}
		if err := installVMFirewall(); err != nil {
			return err
		}
		var lerr error
		if n.proxyL, lerr = net.Listen("tcp4", netip.AddrPortFrom(gatewayAddr, proxyPort).String()); lerr != nil {
			return fmt.Errorf("listen for the egress proxy: %w", lerr)
		}
		if n.dnsL, lerr = net.ListenPacket("udp4", netip.AddrPortFrom(gatewayAddr, dnsPort).String()); lerr != nil {
			return fmt.Errorf("listen for the DNS relay: %w", lerr)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("firecracker: network of VM %s: %w", v.jailID, err)
	}
	dnsServer := netip.AddrPortFrom(netip.MustParseAddr(d.cfg.NetworkDNS[0]), dnsPort)
	dialer := &net.Dialer{Control: d.platform.ControlFunc()}
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, dnsServer.String())
		},
	}
	n.proxy = &egress.Proxy{
		Platform:    d.platform,
		OriginalDst: egress.OriginalDst,
		Dial: func(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", to.String())
		},
		Lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return resolver.LookupNetIP(ctx, "ip4", host)
		},
		OnDeny: n.recordDenial,
	}
	if err := n.setPolicy(runtime.NetworkPolicy{}); err != nil {
		return err
	}
	go func() { _ = n.proxy.Serve(n.proxyL) }()
	go relayDNS(n.dnsL, dnsServer)
	return nil
}

// unpinNetns removes the bind mount that keeps a namespace alive, and its file.
func unpinNetns(path string) {
	_ = unix.Unmount(path, unix.MNT_DETACH)
	_ = os.Remove(path)
}

// createNetns creates a network namespace and pins it to path with a bind mount,
// so that it outlives the thread that made it and the jailer can join it.
func createNetns(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0o400)
	if err != nil {
		return fmt.Errorf("create netns file: %w", err)
	}
	_ = f.Close()
	errc := make(chan error, 1)
	go func() {
		goruntime.LockOSThread()
		orig, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			goruntime.UnlockOSThread()
			errc <- err
			return
		}
		defer func() { _ = orig.Close() }()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			goruntime.UnlockOSThread()
			errc <- fmt.Errorf("unshare the network namespace: %w", err)
			return
		}
		mountErr := unix.Mount("/proc/thread-self/ns/net", path, "", unix.MS_BIND, "")
		if err := unix.Setns(int(orig.Fd()), unix.CLONE_NEWNET); err != nil {
			// The thread stays locked: it exits with this goroutine instead of
			// running other goroutines in the wrong namespace.
			errc <- fmt.Errorf("return to the driver's network namespace: %w", err)
			return
		}
		goruntime.UnlockOSThread()
		if mountErr != nil {
			mountErr = fmt.Errorf("pin the network namespace: %w", mountErr)
		}
		errc <- mountErr
	}()
	if err := <-errc; err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// inNetns runs fn on a thread inside the namespace pinned at path. Sockets fn
// opens stay in that namespace after it returns.
func inNetns(path string, fn func() error) error {
	target, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = target.Close() }()
	errc := make(chan error, 1)
	go func() {
		goruntime.LockOSThread()
		orig, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			goruntime.UnlockOSThread()
			errc <- err
			return
		}
		defer func() { _ = orig.Close() }()
		if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			goruntime.UnlockOSThread()
			errc <- fmt.Errorf("enter the network namespace: %w", err)
			return
		}
		fnErr := fn()
		if err := unix.Setns(int(orig.Fd()), unix.CLONE_NEWNET); err != nil {
			errc <- errors.Join(fnErr, fmt.Errorf("return to the driver's network namespace: %w", err))
			return
		}
		goruntime.UnlockOSThread()
		errc <- fnErr
	}()
	return <-errc
}

// createTap creates a persistent tap device that uid may open.
func createTap(name string, uid int) error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/net/tun: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		return fmt.Errorf("create tap %s: %w", name, err)
	}
	for _, c := range []struct {
		req uint
		val int
	}{{unix.TUNSETOWNER, uid}, {unix.TUNSETGROUP, uid}, {unix.TUNSETPERSIST, 1}} {
		if err := unix.IoctlSetInt(fd, c.req, c.val); err != nil {
			return fmt.Errorf("configure tap %s: %w", name, err)
		}
	}
	return nil
}

func ifaceSocket() (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("socket for interface ioctls: %w", err)
	}
	return fd, nil
}

func setLinkUp(name string) error {
	fd, err := ifaceSocket()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return fmt.Errorf("read flags of %s: %w", name, err)
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr); err != nil {
		return fmt.Errorf("bring %s up: %w", name, err)
	}
	return nil
}

func setIPv4(name string, addr netip.Addr, mask []byte) error {
	fd, err := ifaceSocket()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	for _, c := range []struct {
		req uint
		val []byte
	}{{unix.SIOCSIFADDR, addr.AsSlice()}, {unix.SIOCSIFNETMASK, mask}} {
		ifr, err := unix.NewIfreq(name)
		if err != nil {
			return err
		}
		if err := ifr.SetInet4Addr(c.val); err != nil {
			return err
		}
		if err := unix.IoctlIfreq(fd, c.req, ifr); err != nil {
			return fmt.Errorf("address %s on %s: %w", addr, name, err)
		}
	}
	return nil
}

// installVMFirewall writes the rules of a VM's namespace: TCP from the tap goes
// to the proxy, UDP reaches only the DNS relay, nothing is forwarded, and all
// IPv6 is dropped.
func installVMFirewall() error {
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open netlink: %w", err)
	}
	drop := nftables.ChainPolicyDrop
	v4 := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: "lsb"})
	nat := c.AddChain(&nftables.Chain{
		Name: "redirect", Table: v4, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest,
	})
	c.AddRule(&nftables.Rule{Table: v4, Chain: nat, Exprs: join(matchIIF(tapName), matchL4(unix.IPPROTO_TCP), []expr.Any{
		&expr.Immediate{Register: 1, Data: binaryutil.BigEndian.PutUint16(proxyPort)},
		&expr.Redir{RegisterProtoMin: 1, Flags: 2}, // NF_NAT_RANGE_PROTO_SPECIFIED
	})})
	input := c.AddChain(&nftables.Chain{
		Name: "input", Table: v4, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookInput, Priority: nftables.ChainPriorityFilter, Policy: &drop,
	})
	c.AddRule(&nftables.Rule{Table: v4, Chain: input, Exprs: join(matchIIF("lo"), verdict(expr.VerdictAccept))})
	c.AddRule(&nftables.Rule{Table: v4, Chain: input, Exprs: join(matchIIF(tapName), matchL4(unix.IPPROTO_TCP), matchDport(proxyPort), verdict(expr.VerdictAccept))})
	c.AddRule(&nftables.Rule{Table: v4, Chain: input, Exprs: join(matchIIF(tapName), matchL4(unix.IPPROTO_UDP), matchDport(dnsPort), verdict(expr.VerdictAccept))})
	c.AddChain(&nftables.Chain{
		Name: "forward", Table: v4, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter, Policy: &drop,
	})
	v6 := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv6, Name: "lsb"})
	for _, hook := range []*nftables.ChainHook{nftables.ChainHookInput, nftables.ChainHookForward} {
		name := "input"
		if hook == nftables.ChainHookForward {
			name = "forward"
		}
		chain := c.AddChain(&nftables.Chain{
			Name: name, Table: v6, Type: nftables.ChainTypeFilter,
			Hooknum: hook, Priority: nftables.ChainPriorityFilter, Policy: &drop,
		})
		c.AddRule(&nftables.Rule{Table: v6, Chain: chain, Exprs: join(matchIIF("lo"), verdict(expr.VerdictAccept))})
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("install the VM firewall: %w", err)
	}
	return nil
}

func join(parts ...[]expr.Any) []expr.Any {
	var out []expr.Any
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func verdict(k expr.VerdictKind) []expr.Any { return []expr.Any{&expr.Verdict{Kind: k}} }

func matchIIF(name string) []expr.Any {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: b},
	}
}

func matchL4(proto byte) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
	}
}

func matchDport(port uint16) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
	}
}
