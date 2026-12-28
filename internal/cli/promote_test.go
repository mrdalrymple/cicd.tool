package cli

import (
	"bytes"
	"strings"
	"testing"

	"app/internal/build"
)

func TestFailedPromotionSaysToPromoteAgain(t *testing.T) {
	var out bytes.Buffer
	run := build.Run{ID: "two", Status: "failed", Promotion: "production", PromotedRun: "one",
		Failure: &build.Failure{Kind: build.FailureBuild, Stage: "installer"}}
	printPromotion(&out, "ws", run)
	if got := out.String(); !strings.Contains(got, "promote one production") || strings.Contains(got, "--rebuild") {
		t.Errorf("advice = %q; a rebuild would start another build, not the release", got)
	}
}
