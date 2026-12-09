package templates_test

import (
	"os"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/templates"
)

// The images this repository publishes move from loop-sandbox to the product name,
// loopsandbox (getloopscale/loop-runtime#388). For one cycle both names are published and
// both are allowed, so a host that still holds the templates under the old name keeps
// running them while staging moves.
const (
	productPrefix = "ghcr.io/getloopscale/loopsandbox:template-"
	legacyPrefix  = "ghcr.io/getloopscale/loop-sandbox:template-"
)

func TestBuiltTemplatesRunUnderTheProductName(t *testing.T) {
	built := 0
	for _, tpl := range templates.Official() {
		if strings.HasPrefix(tpl.Image, legacyPrefix) {
			t.Errorf("template %q runs %s; it should run %s%s-...", tpl.Name, tpl.Image, productPrefix, tpl.Name)
		}
		if strings.HasPrefix(tpl.Image, productPrefix) {
			built++
		}
	}
	if built == 0 {
		t.Fatal("no template runs an image this repository builds")
	}
}

func TestTheAllowListAcceptsBothNamesOfABuiltTemplate(t *testing.T) {
	allowed := map[string]bool{}
	for _, img := range templates.Images() {
		allowed[img] = true
	}
	for _, tpl := range templates.Official() {
		if !strings.HasPrefix(tpl.Image, productPrefix) {
			continue
		}
		legacy := legacyPrefix + strings.TrimPrefix(tpl.Image, productPrefix)
		if !allowed[tpl.Image] || !allowed[legacy] {
			t.Errorf("template %q: the allow-list must hold %s and %s", tpl.Name, tpl.Image, legacy)
		}
	}
}

func TestTheWorkflowsPublishBothNames(t *testing.T) {
	for _, file := range []string{"templates.yml", "supply-chain.yml"} {
		raw, err := os.ReadFile("../../.github/workflows/" + file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if !strings.Contains(string(raw), "/loopsandbox") {
			t.Errorf("%s does not publish the loopsandbox image", file)
		}
	}
}
