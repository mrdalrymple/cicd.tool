package build

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestBlockedBuildsSayWhatIsWrong(t *testing.T) {
	unsupported := fmt.Errorf("%w: Docker engine for platform %q: %w", ErrInfrastructureUnavailable, "windows/amd64",
		&PlatformUnsupportedError{Platform: "windows/amd64", Err: errors.New("no context")})
	for name, test := range map[string]struct {
		err                   error
		kind, summary, advice string
	}{
		"platform": {unsupported, BlockedPlatform, "cannot run windows/amd64 stages", "Retrying will not help"},
		"package": {&MissingPackagesError{Packages: []string{"acme/lib@1.0"}}, BlockedPackage,
			"has not been published: acme/lib@1.0", "Build the repository that publishes it"},
		"engine down": {fmt.Errorf("%w: Docker daemon is unavailable: refused\nStart it", ErrInfrastructureUnavailable),
			BlockedInfrastructure, "could not start: Docker daemon is unavailable: refused", "then retry"},
	} {
		t.Run(name, func(t *testing.T) {
			item := BlockedBuild{Reason: test.err.Error()}
			item.Kind, item.Subject = ClassifyBlocked(test.err)
			item.Explain()
			if item.Kind != test.kind || !strings.Contains(item.Summary, test.summary) || !strings.Contains(item.Advice, test.advice) {
				t.Fatalf("blocked = %+v", item)
			}
			if strings.Contains(item.Summary, "\n") || strings.Contains(item.Summary, ErrInfrastructureUnavailable.Error()) {
				t.Fatalf("summary = %q, want one line without the general error", item.Summary)
			}
		})
	}
	// Blocked before kinds were recorded.
	old := BlockedBuild{Reason: "package dependency is not available: nothing published matches acme/lib@1.0"}
	old.Explain()
	if !strings.Contains(old.Summary, "acme/lib@1.0") {
		t.Fatalf("summary without a kind = %q, want the reason", old.Summary)
	}
}
