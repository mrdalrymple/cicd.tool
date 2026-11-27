package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestInitHelpPrintsUsageAndOptions(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"init", "--help"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Usage: cicd init [options]") ||
		!strings.Contains(output.String(), "--control-repo") {
		t.Fatalf("help output does not describe init options: %q", output.String())
	}
}
