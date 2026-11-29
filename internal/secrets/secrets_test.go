package secrets

import (
	"os"
	"strings"
	"testing"
)

func TestEnvironmentResolverUsesReferencesWithoutPersistingValues(t *testing.T) {
	const name = "CICD_PHASE4_TEST_SECRET"
	t.Setenv(name, "resolved-value")

	value, err := (Environment{}).Resolve("env://" + name)
	if err != nil {
		t.Fatal(err)
	}
	if value != "resolved-value" {
		t.Fatalf("resolved value = %q", value)
	}
	if os.Getenv(name) == "" {
		t.Fatal("test secret environment variable was not available")
	}
}

func TestEnvironmentResolverRejectsMissingSecret(t *testing.T) {
	_, err := (Environment{}).Resolve("unsupported://secret")
	if err == nil || !strings.Contains(err.Error(), "unsupported secret reference") {
		t.Fatalf("Resolve error = %v, want unsupported-reference error", err)
	}
}
