//go:build firecracker

package firecracker

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// networkDriver is a test driver whose VMs have a network. It needs the jailer.
func networkDriver(t *testing.T) *Driver {
	t.Helper()
	d := testDriver(t)
	if !d.jailed() {
		t.Skip("LOOPSANDBOX_FC_JAILER is unset: a sandbox network needs the jailer (make fc-test-jailer)")
	}
	cfg := d.cfg
	cfg.NetworkDNS = []string{defaultNetworkDNS}
	cfg.StateDir = d.cfg.StateDir + "n"
	t.Cleanup(func() { _ = os.RemoveAll(cfg.StateDir) })
	nd, err := New(cfg)
	if err != nil {
		t.Fatalf("new driver with a network: %v", err)
	}
	t.Cleanup(func() { _ = nd.Close() })
	return nd
}

// reach reports whether a TCP connection from inside the sandbox to addr gets
// an HTTP answer within a few seconds.
func reach(t *testing.T, d *Driver, id runtime.SandboxID, url string) bool {
	t.Helper()
	res, err := d.Exec(context.Background(), id, runtime.ExecRequest{Cmd: []string{"curl", "-s", "-o", "/dev/null", "-m", "8", url}})
	if err != nil {
		t.Fatalf("exec curl %s: %v", url, err)
	}
	return res.ExitCode == 0
}

// hostIPv4 is an address of this host other than loopback: where a service the
// API's host runs would be reached.
func hostIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
			return ipn.IP.String()
		}
	}
	t.Fatal("this host has no IPv4 address other than loopback")
	return ""
}

func TestFirecracker_network_reaches_the_internet_and_never_the_platform(t *testing.T) {
	d := networkDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "net-a", TenantID: "a"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !reach(t, d, "net-a", "http://example.com/") {
		t.Fatal("a sandbox with the default policy could not fetch http://example.com/")
	}

	// A service on this host, as the API is, answers the test but not the sandbox.
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = fmt.Fprint(c, "HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\nok")
			_ = c.Close()
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port
	hostURL := fmt.Sprintf("http://%s:%d/", hostIPv4(t), port)
	if c, err := net.Dial("tcp4", strings.TrimSuffix(strings.TrimPrefix(hostURL, "http://"), "/")); err != nil {
		t.Fatalf("the host service does not answer the test itself, so the case proves nothing: %v", err)
	} else {
		_ = c.Close()
	}
	for _, url := range []string{
		"http://169.254.169.254/latest/meta-data/",
		hostURL,
		fmt.Sprintf("http://%s:%d/", gatewayAddr, port),
		fmt.Sprintf("http://127.0.0.1:%d/", port),
	} {
		if reach(t, d, "net-a", url) {
			t.Errorf("the sandbox reached %s", url)
		}
	}
	denials, err := d.NetworkDenials(ctx, "net-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, dn := range denials {
		seen[dn.Destination] = true
	}
	if !seen["169.254.169.254:80"] {
		t.Errorf("no denial recorded for the metadata service: %+v", denials)
	}
}

func TestFirecracker_network_rules_limit_the_sandbox_and_change_while_it_runs(t *testing.T) {
	d := networkDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "net-r", TenantID: "a", AllowOut: []string{"example.com"}, DenyOut: []string{"0.0.0.0/0"}}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !reach(t, d, "net-r", "http://example.com/") {
		t.Error("the host in allow_out could not be fetched")
	}
	if reach(t, d, "net-r", "http://example.org/") {
		t.Error("a host outside allow_out was fetched")
	}
	if err := d.UpdateNetwork(ctx, "net-r", runtime.NetworkPolicy{}); err != nil {
		t.Fatalf("UpdateNetwork: %v", err)
	}
	if !reach(t, d, "net-r", "http://example.org/") {
		t.Error("after the rules were removed, http://example.org/ could not be fetched")
	}
	// Rules survive a pause.
	if err := d.UpdateNetwork(ctx, "net-r", runtime.NetworkPolicy{DenyOut: []string{"0.0.0.0/0"}}); err != nil {
		t.Fatalf("UpdateNetwork: %v", err)
	}
	if err := d.Pause(ctx, "net-r"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := d.Resume(ctx, "net-r"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if reach(t, d, "net-r", "http://example.org/") {
		t.Error("after a pause and resume, the sandbox lost its deny rule")
	}
}

// Two sandboxes, a listener in one: the other cannot connect to it at any address
// the first one has.
func TestFirecracker_network_a_sandbox_does_not_reach_another(t *testing.T) {
	d := networkDriver(t)
	ctx := context.Background()
	for _, id := range []runtime.SandboxID{"net-x", "net-y"} {
		if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: id, TenantID: string(id)}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}
	if _, err := d.StartProcess(ctx, "net-y", runtime.ProcessSpec{Cmd: []string{"python3", "-m", "http.server", "8080", "--bind", "0.0.0.0", "--directory", "/tmp"}}); err != nil {
		t.Fatalf("start a server in net-y: %v", err)
	}
	if !waitReach(t, d, "net-y", "http://127.0.0.1:8080/") {
		t.Fatal("net-y's server does not answer net-y itself, so the case proves nothing")
	}
	res, err := d.Exec(ctx, "net-y", runtime.ExecRequest{Cmd: []string{"sh", "-c", "ip -4 -o addr show | awk '{print $4}' | cut -d/ -f1"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range strings.Fields(string(res.Stdout)) {
		if ip == "127.0.0.1" {
			continue
		}
		if reach(t, d, "net-x", "http://"+ip+":8080/") {
			t.Errorf("net-x reached net-y's server at %s", ip)
		}
	}
}

func waitReach(t *testing.T, d *Driver, id runtime.SandboxID, url string) bool {
	t.Helper()
	for i := 0; i < 20; i++ {
		if reach(t, d, id, url) {
			return true
		}
	}
	return false
}

// run executes a shell script in the sandbox and returns its exit code and output.
func run(t *testing.T, d *Driver, id runtime.SandboxID, script string) (int, string) {
	t.Helper()
	res, err := d.Exec(context.Background(), id, runtime.ExecRequest{Cmd: []string{"sh", "-c", script}})
	if err != nil {
		t.Fatalf("exec %q: %v", script, err)
	}
	return res.ExitCode, string(res.Stdout) + string(res.Stderr)
}

// urlopen is how a Python program in the sandbox fetches a URL: the standard
// library verifies the server's certificate against the guest's trust store.
func urlopen(url string) string {
	return fmt.Sprintf(`python3 -c 'import urllib.request; urllib.request.urlopen(%q, timeout=15)'`, url)
}

// A sandbox limited to one host by name reaches it over HTTPS with the
// certificate verified, and nothing else: not another host, not a raw address
// outside the rules. Name resolution keeps working for every name.
func TestFirecracker_network_allows_a_host_by_name_over_https_and_nothing_else(t *testing.T) {
	d := networkDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "net-h", TenantID: "a", AllowOut: []string{"pypi.org"}, DenyOut: []string{"0.0.0.0/0"}}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if code, out := run(t, d, "net-h", "getent ahostsv4 example.org"); code != 0 || strings.TrimSpace(out) == "" {
		t.Errorf("a name outside allow_out does not resolve (exit %d): %s", code, out)
	}
	if code, out := run(t, d, "net-h", urlopen("https://pypi.org/simple/pip/")); code != 0 {
		t.Errorf("python could not fetch https://pypi.org/simple/pip/, which allow_out names (exit %d): %s", code, out)
	}
	if code, out := run(t, d, "net-h", "curl -fsS -o /dev/null -m 15 https://pypi.org/simple/pip/"); code != 0 {
		t.Errorf("curl could not fetch https://pypi.org/simple/pip/, which allow_out names (exit %d): %s", code, out)
	}
	if code, _ := run(t, d, "net-h", urlopen("https://example.org/")); code == 0 {
		t.Error("https://example.org/ was fetched, and allow_out names only pypi.org")
	}
	if code, _ := run(t, d, "net-h", "curl -s -o /dev/null -m 8 http://1.1.1.1/"); code == 0 {
		t.Error("http://1.1.1.1/ was reached, and deny_out covers every address allow_out does not name")
	}

	denials, err := d.NetworkDenials(ctx, "net-h", 100)
	if err != nil {
		t.Fatal(err)
	}
	hosts, destinations := map[string]bool{}, map[string]bool{}
	for _, dn := range denials {
		hosts[dn.Host] = true
		destinations[dn.Destination] = true
	}
	if !hosts["example.org"] {
		t.Errorf("no denial names example.org: %+v", denials)
	}
	if !destinations["1.1.1.1:80"] {
		t.Errorf("no denial for 1.1.1.1:80: %+v", denials)
	}
	for _, dn := range denials {
		if dn.Host == "pypi.org" {
			t.Errorf("a connection to pypi.org was refused: %+v", dn)
		}
	}
}

// The guest trusts the public web PKI, so a program that verifies certificates,
// as curl and Python do by default, can use HTTPS.
func TestFirecracker_network_guest_verifies_public_certificates(t *testing.T) {
	d := networkDriver(t)
	ctx := context.Background()
	if _, err := d.Create(ctx, runtime.CreateRequest{SandboxID: "net-t", TenantID: "a"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, script := range []string{
		"curl -fsS -o /dev/null -m 15 https://example.com/",
		urlopen("https://example.com/"),
	} {
		if code, out := run(t, d, "net-t", script); code != 0 {
			t.Errorf("%s: exit %d: %s", script, code, out)
		}
	}
}
