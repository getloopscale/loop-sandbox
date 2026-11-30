//go:build linux

package agent

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-sandbox/internal/agentproto"
)

// shellOutput runs one command line in a terminal started in workDir and returns what the
// terminal printed until the shell exited.
func shellOutput(t *testing.T, workDir, line string) string {
	t.Helper()
	client, server := net.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- ServePTY(server, workDir)
		_ = server.Close()
	}()

	printed := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(client)
		printed <- string(out)
	}()
	if err := agentproto.WritePTYData(client, []byte(line+"\nexit\n")); err != nil {
		t.Fatalf("write to the terminal: %v", err)
	}

	select {
	case out := <-printed:
		if err := <-served; err != nil {
			t.Fatalf("ServePTY: %v", err)
		}
		return out
	case <-time.After(10 * time.Second):
		t.Fatal("the terminal did not close after exit")
		return ""
	}
}

// The console tells the user "The shell starts in /workspace". It started in the agent's own
// directory, the filesystem root, so `ls` showed system directories and none of the user's files.
func TestTerminalStartsInTheWorkspace(t *testing.T) {
	workspace := t.TempDir()

	out := shellOutput(t, workspace, "echo cwd=$(pwd)")

	if !strings.Contains(out, "cwd="+workspace) {
		t.Fatalf("the shell did not start in %s; terminal printed:\n%s", workspace, out)
	}
}

func TestTerminalRefusesAWorkspaceThatDoesNotExist(t *testing.T) {
	_, server := net.Pipe()
	defer func() { _ = server.Close() }()

	err := ServePTY(server, t.TempDir()+"/missing")

	if err == nil {
		t.Fatal("ServePTY started a shell in a directory that does not exist")
	}
}
