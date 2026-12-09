package templates_test

import (
	"os"
	"strings"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/templates"
)

// The images this repository publishes are named after the product, loopsandbox
// (getloopscale/loop-runtime#388). The old name, loop-sandbox, is neither run, allowed nor
// published.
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

func TestTheAllowListHoldsNoImageUnderTheOldName(t *testing.T) {
	for _, img := range templates.Images() {
		if strings.HasPrefix(img, legacyPrefix) {
			t.Errorf("the allow-list still holds %s", img)
		}
	}
}

func TestTheWorkflowsPublishOnlyTheProductName(t *testing.T) {
	for _, file := range []string{"templates.yml", "supply-chain.yml"} {
		raw, err := os.ReadFile("../../.github/workflows/" + file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		text := string(raw)
		if !strings.Contains(text, "/loopsandbox") {
			t.Errorf("%s does not publish the loopsandbox image", file)
		}
		if strings.Contains(text, "${{ github.repository }}") {
			t.Errorf("%s still publishes under the repository name, loop-sandbox", file)
		}
	}
}
