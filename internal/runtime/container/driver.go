package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// namePrefix is the container name prefix for managed sandboxes.
const namePrefix = "lsb-sbx-"

// ErrImageNotAllowed is runtime.ErrImageNotAllowed, kept under this name for the
// callers and tests of this package.
var ErrImageNotAllowed = runtime.ErrImageNotAllowed

// ErrHostNotHardened is returned when the Docker daemon's default seccomp profile
// is disabled — the driver fails closed rather than run untrusted code unconfined.
var ErrHostNotHardened = errors.New("docker daemon seccomp default is unconfined/absent")

// Default resource bounds applied to every sandbox when the request omits them,
// so no sandbox is ever unbounded (deny by default, limits always applied).
const (
	defaultCPUNanos    = 1_000_000_000 // 1 core
	defaultMemoryBytes = 512 << 20     // 512 MiB
	defaultPidsLimit   = 128
)

// Driver implements runtime.Driver by creating hardened Docker containers on the
// node. It is the M2 default runtime; gVisor is selected per-request via OCIRuntime.
type Driver struct {
	cli          *client.Client
	defaultImage string
	apparmor     string          // "docker-default" when the host supports AppArmor, else ""
	allowed      map[string]bool // image allow-list (defaultImage always permitted)
	agentVolume  string          // volume holding lsb-agent; "" when sandboxes run without the agent
	instance     string          // the deployment this driver belongs to; "" when not set
	networkDNS   []string        // resolvers of a sandbox; empty when sandboxes have no network
}

var _ runtime.InstanceScoped = (*Driver)(nil)

// SetInstance names the deployment the driver belongs to. Containers created
// afterwards carry it as a label, and ListOrphans returns only those that do.
// Call it before the driver is used.
func (d *Driver) SetInstance(id string) { d.instance = id }

// New returns a container Driver over a Docker client. defaultImage is used when a
// create request carries no image. apparmor is the AppArmor profile to apply (or
// "" when unavailable). allowedImages restricts which images may be pulled/run.
func New(cli *client.Client, defaultImage, apparmor string, allowedImages []string) *Driver {
	if defaultImage == "" {
		defaultImage = "busybox:latest"
	}
	allowed := map[string]bool{defaultImage: true}
	for _, img := range allowedImages {
		if img != "" {
			allowed[img] = true
		}
	}
	return &Driver{cli: cli, defaultImage: defaultImage, apparmor: apparmor, allowed: allowed}
}

// withDefaults fills unset resource bounds so every sandbox is limited.
func withDefaults(req runtime.CreateRequest) runtime.CreateRequest {
	if req.CPUNanos == 0 {
		req.CPUNanos = defaultCPUNanos
	}
	if req.MemoryBytes == 0 {
		req.MemoryBytes = defaultMemoryBytes
	}
	if req.PidsLimit == 0 {
		req.PidsLimit = defaultPidsLimit
	}
	return req
}

// NewFromEnv builds a Driver from the ambient Docker environment and verifies the
// host is hardened (fail-closed on unconfined seccomp), detecting AppArmor support.
func NewFromEnv(defaultImage string, allowedImages ...string) (*Driver, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	apparmor, err := verifyHost(context.Background(), cli)
	if err != nil {
		return nil, err
	}
	d := New(cli, defaultImage, apparmor, allowedImages)
	if bin := os.Getenv(AgentBinEnv); bin != "" {
		if err := d.EnableAgent(context.Background(), bin); err != nil {
			return nil, fmt.Errorf("%s=%s: %w", AgentBinEnv, bin, err)
		}
	}
	if v := os.Getenv(NetworkEnv); v != "" {
		var dns []string
		if v != "on" {
			dns = strings.Split(v, ",")
		}
		if err := d.EnableNetwork(dns...); err != nil {
			return nil, fmt.Errorf("%s=%s: %w", NetworkEnv, v, err)
		}
	}
	return d, nil
}

// verifyHost fails closed if the daemon's default seccomp profile is unconfined/
// absent, and reports whether AppArmor is available so the profile can pin it.
func verifyHost(ctx context.Context, cli *client.Client) (apparmor string, err error) {
	info, err := cli.Info(ctx)
	if err != nil {
		return "", fmt.Errorf("docker info: %w", err)
	}
	seccompOK, hasAppArmor := false, false
	for _, opt := range info.SecurityOptions {
		// Format: "name=seccomp,profile=builtin", "name=apparmor", ...
		if strings.Contains(opt, "name=seccomp") && !strings.Contains(opt, "profile=unconfined") {
			seccompOK = true
		}
		if strings.Contains(opt, "name=apparmor") {
			hasAppArmor = true
		}
	}
	if !seccompOK {
		return "", ErrHostNotHardened
	}
	if hasAppArmor {
		return "docker-default", nil
	}
	return "", nil
}

// Name implements runtime.Driver.
func (d *Driver) Name() string { return "container" }

// Images implements runtime.ImageDriver: the allow-list, default image included,
// in sorted order.
func (d *Driver) Images() runtime.ImagePolicy {
	allowed := make([]string, 0, len(d.allowed))
	for img := range d.allowed {
		allowed = append(allowed, img)
	}
	slices.Sort(allowed)
	return runtime.ImagePolicy{Supported: true, Allowed: allowed}
}

func containerName(id runtime.SandboxID) string { return namePrefix + string(id) }

// Create pulls the image if needed, then creates and starts a hardened container.
func (d *Driver) Create(ctx context.Context, req runtime.CreateRequest) (*runtime.Sandbox, error) {
	req = withDefaults(req)
	img := req.Image
	if img == "" {
		img = d.defaultImage
	}
	if !d.allowed[img] {
		return nil, fmt.Errorf("%w: %q", ErrImageNotAllowed, img)
	}
	if err := d.ensureImage(ctx, img); err != nil {
		return nil, err
	}
	guardID := ""
	if d.networked(req) {
		id, err := d.startGuard(ctx, req, d.defaultImage)
		if err != nil {
			return nil, err
		}
		guardID = id
	}
	// Cleanup with a cancel-immune context so teardown survives a cancelled create.
	dropGuard := func() {
		if guardID != "" {
			_ = d.removeGuard(context.WithoutCancel(ctx), req.SandboxID)
		}
	}
	cfg, host := hardenedConfig(Spec{
		NetworkContainer: guardID,
		SandboxID:        string(req.SandboxID),
		TenantID:         req.TenantID,
		Image:            img,
		Runtime:          req.OCIRuntime,
		AppArmorProfile:  d.apparmor,
		CPUNanos:         req.CPUNanos,
		MemoryBytes:      req.MemoryBytes,
		PidsLimit:        req.PidsLimit,
		GPU:              req.GPU,
		AgentVolume:      d.agentVolume,
		Instance:         d.instance,
	})
	created, err := d.cli.ContainerCreate(ctx, cfg, host, nil, nil, containerName(req.SandboxID))
	if err != nil {
		dropGuard()
		return nil, fmt.Errorf("container create: %w", err)
	}
	if err := d.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		_ = d.cli.ContainerRemove(context.WithoutCancel(ctx), created.ID, container.RemoveOptions{Force: true})
		dropGuard()
		return nil, fmt.Errorf("container start: %w", err)
	}
	return &runtime.Sandbox{ID: req.SandboxID, State: runtime.StateRunning}, nil
}

// Inspect maps the container state to the runtime state. An unknown container is
// reported as destroyed (nothing running).
func (d *Driver) Inspect(ctx context.Context, id runtime.SandboxID) (*runtime.Sandbox, error) {
	info, err := d.cli.ContainerInspect(ctx, containerName(id))
	if errdefs.IsNotFound(err) {
		return &runtime.Sandbox{ID: id, State: runtime.StateDestroyed}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("container inspect: %w", err)
	}
	st := runtime.StatePending
	if info.State != nil && info.State.Running {
		st = runtime.StateRunning
	} else if info.State != nil && (info.State.Dead || info.State.Status == "exited") {
		st = runtime.StateDestroyed
	}
	return &runtime.Sandbox{ID: id, State: st}, nil
}

// Destroy stops and removes the container. It is idempotent: an unknown container
// is not an error (desired end state reached), and neither is a container another
// destroy of the same sandbox is already removing.
func (d *Driver) Destroy(ctx context.Context, id runtime.SandboxID) error {
	// The sandbox goes first: the guard is what keeps its network closed.
	if err := d.removeContainer(ctx, containerName(id)); err != nil {
		return fmt.Errorf("container remove: %w", err)
	}
	return d.removeGuard(ctx, id)
}

// removeContainer force-removes a container. A container that does not exist, or
// that the daemon is already removing for another caller, ends up gone without
// this call, so neither is an error.
func (d *Driver) removeContainer(ctx context.Context, name string) error {
	err := d.cli.ContainerRemove(ctx, name, container.RemoveOptions{Force: true})
	if err == nil || errdefs.IsNotFound(err) || removalInProgress(err) {
		return nil
	}
	return err
}

// removalInProgress reports the daemon's conflict for a container that another
// request is already removing.
func removalInProgress(err error) bool {
	return errdefs.IsConflict(err) && strings.Contains(err.Error(), "is already in progress")
}

// ListOrphans returns managed sandbox containers still present on the node — used
// by the reconciler (M4) to reap sandboxes with no live record. With an instance
// set, only the containers of that deployment are returned: another deployment
// on the same Docker host has its own records, and reaping by ours would destroy
// its live sandboxes.
func (d *Driver) ListOrphans(ctx context.Context) ([]runtime.Sandbox, error) {
	f := filters.NewArgs(filters.Arg("label", LabelManaged+"=true"))
	if d.instance != "" {
		f.Add("label", LabelInstance+"="+d.instance)
	}
	list, err := d.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return nil, fmt.Errorf("container list: %w", err)
	}
	return orphansFrom(list), nil
}

// orphansFrom turns the managed containers into one entry per sandbox. A sandbox
// with a network has two containers; its state is the sandbox container's.
//
// Only a sandbox container that really ended is reported as destroyed, because
// the reconciler tears down a recorded running sandbox in that state. A container
// being created, paused, restarted or removed is pending: it is live, or an API
// call is already taking it down. So is a guard whose sandbox container is not
// there, which is what a create shows before the sandbox container exists and a
// destroy shows between its two removals. A guard with no record is still reaped,
// since the reconciler destroys an unrecorded sandbox in any state.
func orphansFrom(list []container.Summary) []runtime.Sandbox {
	out := make([]runtime.Sandbox, 0, len(list))
	index := map[runtime.SandboxID]int{}
	for _, c := range list {
		id := runtime.SandboxID(c.Labels[LabelSandboxID])
		guard := c.Labels[LabelRole] == roleNetguard
		state := runtime.StatePending
		switch {
		case guard:
		case c.State == "running":
			state = runtime.StateRunning
		case c.State == "exited" || c.State == "dead":
			state = runtime.StateDestroyed
		}
		if i, seen := index[id]; seen {
			if !guard {
				out[i].State = state
			}
			continue
		}
		index[id] = len(out)
		out = append(out, runtime.Sandbox{ID: id, TenantID: c.Labels[LabelTenantID], State: state})
	}
	return out
}

// ensureImage pulls the image if it is not already present locally.
func (d *Driver) ensureImage(ctx context.Context, ref string) error {
	if _, err := d.cli.ImageInspect(ctx, ref); err == nil {
		return nil
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("image inspect: %w", err)
	}
	rc, err := d.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return &runtime.ImagePullError{Image: ref, Missing: imageMissing(err), Err: err}
	}
	defer func() { _ = rc.Close() }()
	if err := drainPull(rc); err != nil {
		return &runtime.ImagePullError{Image: ref, Err: err}
	}
	return nil
}

// imageMissing reports whether the daemon said the registry has no such image or
// refused access to it. A retry does not change either answer.
func imageMissing(err error) bool {
	return errdefs.IsNotFound(err) || errdefs.IsUnauthorized(err) || errdefs.IsPermissionDenied(err)
}

// drainPull reads the progress stream of a pull to its end. The daemon answers
// 200 once the pull starts, so a failure after that arrives as an "error" field
// in the stream and not as the status of the response.
func drainPull(r io.Reader) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read the pull progress: %w", err)
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
	}
}

var _ runtime.Driver = (*Driver)(nil)
