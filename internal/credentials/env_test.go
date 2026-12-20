package credentials

import (
	"strings"
	"testing"
)

func TestEnvironmentResolvesVariable(t *testing.T) {
	t.Setenv("PHASE4_TEST_SECRET", "resolved-value")
	value, err := (Environment{}).Resolve("PHASE4_TEST_SECRET")
	if err != nil || value != "resolved-value" {
		t.Fatalf("Resolve = %q, %v", value, err)
	}
}

func TestEnvironmentRejectsMissingEmptyAndInvalid(t *testing.T) {
	t.Setenv("PHASE4_EMPTY", "")
	for _, ref := range []string{"PHASE4_UNSET_VARIABLE", "PHASE4_EMPTY", "not a name", "unsupported://secret"} {
		if _, err := (Environment{}).Resolve(ref); err == nil {
			t.Errorf("Resolve(%q) succeeded, want an error", ref)
		}
	}
	_, err := (Environment{}).Resolve("PHASE4_UNSET_VARIABLE")
	if err == nil || !strings.Contains(err.Error(), "PHASE4_UNSET_VARIABLE") {
		t.Fatalf("error %v should name the variable", err)
	}
}
