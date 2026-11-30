package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/domain"
)

func TestValidateSandboxPath_accepts_workspace_paths(t *testing.T) {
	for _, p := range []string{"/workspace", "/workspace/main.py", "/workspace/a/b.txt"} {
		if _, err := domain.ValidateSandboxPath(p); err != nil {
			t.Errorf("ValidateSandboxPath(%q) = %v, want ok", p, err)
		}
	}
}

func TestValidateSandboxPath_rejects_traversal_and_escapes(t *testing.T) {
	bad := []string{
		"",                         // empty
		"relative/path",            // not absolute
		"/etc/passwd",              // outside workspace
		"/workspace/../etc/passwd", // traversal
		"/workspace/..",            // traversal
		"/work",                    // prefix-but-not-workspace
		"/workspaces/x",            // sibling prefix
		"/workspace/\x00evil",      // NUL
	}
	for _, p := range bad {
		if _, err := domain.ValidateSandboxPath(p); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("ValidateSandboxPath(%q) = %v, want ErrInvalidArgument", p, err)
		}
	}
}

func TestValidateSandboxPath_normalizes(t *testing.T) {
	got, err := domain.ValidateSandboxPath("/workspace//a///b/")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got != "/workspace/a/b" {
		t.Errorf("cleaned = %q, want /workspace/a/b", got)
	}
}

// A refused path must tell the caller which field was wrong and what a valid one
// looks like: "invalid argument" alone left SDK users guessing that a relative
// path was the problem.
func TestValidateSandboxPath_names_the_field_and_the_rule(t *testing.T) {
	_, err := domain.ValidateSandboxPath("notes/a.txt")

	var verr *domain.ValidationError
	if !errors.As(err, &verr) || verr.Field != "path" {
		t.Fatalf("err = %v, want a ValidationError on field path", err)
	}
	if want := "absolute path under /workspace"; !strings.Contains(verr.Reason, want) {
		t.Errorf("reason = %q, want it to mention %q", verr.Reason, want)
	}
}
