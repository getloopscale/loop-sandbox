package container

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	dcontainer "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"

	"github.com/getloopscale/loop-sandbox/internal/runtime"
)

// The reconciler tears down a recorded running sandbox only when the orphan
// listing says it ended. A container that is being created, paused, restarted
// or removed has not ended, and calling it destroyed made the reconciler kill
// live sandboxes and race the API's own destroy.
func TestOrphansReportOnlyAnExitedOrDeadContainerAsEnded(t *testing.T) {
	cases := []struct {
		dockerState string
		want        runtime.State
	}{
		{"running", runtime.StateRunning},
		{"exited", runtime.StateDestroyed},
		{"dead", runtime.StateDestroyed},
		{"created", runtime.StatePending},
		{"paused", runtime.StatePending},
		{"restarting", runtime.StatePending},
		{"removing", runtime.StatePending},
	}
	for _, tc := range cases {
		t.Run(tc.dockerState, func(t *testing.T) {
			got := orphansFrom([]dcontainer.Summary{
				{State: "running", Labels: map[string]string{LabelSandboxID: "sbx_1", LabelRole: roleNetguard}},
				{State: tc.dockerState, Labels: map[string]string{LabelSandboxID: "sbx_1", LabelTenantID: "tnt_1"}},
			})

			if len(got) != 1 || got[0].State != tc.want {
				t.Fatalf("orphans = %+v, want one sandbox in state %s", got, tc.want)
			}
		})
	}
}

// fakeDaemon answers the Docker API calls Destroy makes. remove maps a container
// name to the status and message its DELETE answers.
func fakeDaemon(t *testing.T, remove map[string]struct {
	status  int
	message string
}) (*Driver, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var removed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || !strings.Contains(r.URL.Path, "/containers/") {
			http.Error(w, `{"message":"unexpected call"}`, http.StatusTeapot)
			return
		}
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		mu.Lock()
		removed = append(removed, name)
		mu.Unlock()
		answer, ok := remove[name]
		if !ok {
			answer.status = http.StatusNoContent
		}
		if answer.status == http.StatusNoContent {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.status)
		_, _ = fmt.Fprintf(w, `{"message":%q}`, answer.message)
	}))
	t.Cleanup(srv.Close)
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return New(cli, "busybox:latest", "", nil), &removed
}

// Two destroys of one sandbox can overlap: the API's and the reconciler's, or
// the TTL job's. The daemon answers the second removal of a container with a
// conflict while the first one runs. The sandbox is going away either way, so
// that is the end state the caller asked for, not a failure.
func TestDestroyWhileAnotherRemovalIsInProgressSucceeds(t *testing.T) {
	inProgress := func(name string) struct {
		status  int
		message string
	} {
		return struct {
			status  int
			message string
		}{http.StatusConflict, "removal of container " + name + " is already in progress"}
	}
	id := runtime.SandboxID("sbx_1")
	for _, busy := range []string{containerName(id), guardName(id)} {
		t.Run(busy, func(t *testing.T) {
			d, removed := fakeDaemon(t, map[string]struct {
				status  int
				message string
			}{busy: inProgress(busy)})

			if err := d.Destroy(context.Background(), id); err != nil {
				t.Fatalf("Destroy = %v, want success", err)
			}
			if len(*removed) != 2 {
				t.Errorf("removed %v, want the sandbox and its guard", *removed)
			}
		})
	}
}

func TestDestroyStillFailsOnAnotherConflict(t *testing.T) {
	id := runtime.SandboxID("sbx_1")
	d, _ := fakeDaemon(t, map[string]struct {
		status  int
		message string
	}{containerName(id): {http.StatusConflict, "some other conflict"}})

	if err := d.Destroy(context.Background(), id); err == nil {
		t.Fatal("Destroy = nil, want the conflict reported")
	}
}
