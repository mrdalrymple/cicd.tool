package pkgref

import (
	"strings"
	"testing"
)

func TestParseSelector(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for value, want := range map[string]Selector{
		"0.1.0":          {Label: "0.1.0"},
		"commit:ABCDEF1": {Commit: "abcdef1"},
		digest:           {Digest: digest},
	} {
		if got, err := ParseSelector(value); err != nil || got != want {
			t.Errorf("ParseSelector(%q) = %#v, %v, want %#v", value, got, err, want)
		}
	}
	for _, value := range []string{"", "commit:abcdef", "commit:xyzxyzx", "sha256:abc", "tag:1", "Stable", "con", "nul.1", "a/b", ".hidden", "1."} {
		if _, err := ParseSelector(value); err == nil {
			t.Errorf("ParseSelector(%q) succeeded", value)
		}
	}
}
