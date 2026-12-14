package sourcelink

import (
	"strings"
	"testing"
)

func TestCommitURL(t *testing.T) {
	configured := []Pattern{{Host: "git.example.com", Commit: "https://git.example.com/{path}/-/commit/{sha}"}}
	for remote, want := range map[string]string{
		"https://github.com/Acme/Tool.git":       "https://github.com/Acme/Tool/commit/abc",
		"git@github.com:acme/tool.git":           "https://github.com/acme/tool/commit/abc",
		"ssh://git@GitHub.com:22/acme/tool":      "https://github.com/acme/tool/commit/abc",
		"https://git.example.com/group/sub/tool": "https://git.example.com/group/sub/tool/-/commit/abc",
		"https://elsewhere.test/acme/tool":       "",
		`C:\repos\tool`:                          "",
		"file:///srv/tool.git":                   "",
	} {
		if got := CommitURL(configured, remote, "abc"); got != want {
			t.Errorf("CommitURL(%q) = %q, want %q", remote, got, want)
		}
	}
	override := []Pattern{{Host: "github.com", Commit: "https://mirror.test/{path}?c={sha}"}}
	if got := CommitURL(override, "https://github.com/acme/tool", "abc"); got != "https://mirror.test/acme/tool?c=abc" {
		t.Errorf("configured pattern did not override the built-in one: %q", got)
	}
}

func TestValidate(t *testing.T) {
	valid := Pattern{Host: "git.example.com", Commit: "https://git.example.com/{path}/{sha}"}
	if err := Validate([]Pattern{valid}); err != nil {
		t.Fatal(err)
	}
	for want, patterns := range map[string][]Pattern{
		"host":                {{Host: "https://git.example.com", Commit: valid.Commit}},
		"more than once":      {valid, valid},
		"must contain {sha}":  {{Host: "a.test", Commit: "https://a.test/{path}"}},
		"unknown placeholder": {{Host: "a.test", Commit: "https://a.test/{repo}/{sha}"}},
		"http or https":       {{Host: "a.test", Commit: "javascript:alert('{sha}')"}},
	} {
		if err := Validate(patterns); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate(%v) = %v, want an error containing %q", patterns, err, want)
		}
	}
}
