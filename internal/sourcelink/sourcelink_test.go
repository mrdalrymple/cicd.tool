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
		"https://elsewhere.test:8443/acme/tool":  "https://elsewhere.test:8443/acme/tool/commit/abc",
		"http://me:secret@elsewhere.test/a/b":    "http://elsewhere.test/a/b/commit/abc",
		"git@elsewhere.test:acme/tool.git":       "https://elsewhere.test/acme/tool/commit/abc",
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

func TestFileURL(t *testing.T) {
	configured := []Pattern{
		{Host: "git.example.com", Commit: "https://git.example.com/{path}/-/commit/{sha}", File: "https://git.example.com/{path}/-/blob/{sha}/{file}#L{line}"},
		{Host: "other.test", Commit: "https://other.test/{path}/{sha}"},
	}
	for remote, want := range map[string][2]string{
		"https://me:secret@github.com/Acme/Control.git": {"https://github.com/Acme/Control/blob/abc/a%20b/c.yaml#L12", "https://github.com/Acme/Control/blob/abc/a%20b/c.yaml"},
		"git@git.example.com:acme/control.git":          {"https://git.example.com/acme/control/-/blob/abc/a%20b/c.yaml#L12", "https://git.example.com/acme/control/-/blob/abc/a%20b/c.yaml"},
		"https://other.test/acme/control":               {"https://other.test/acme/control/blob/abc/a%20b/c.yaml#L12", "https://other.test/acme/control/blob/abc/a%20b/c.yaml"},
	} {
		if got := FileURL(configured, remote, "abc", "a b/c.yaml", 12); got != want[0] {
			t.Errorf("FileURL(%q) = %q, want %q", remote, got, want[0])
		}
		if got := FileURL(configured, remote, "abc", "a b/c.yaml", 0); got != want[1] {
			t.Errorf("FileURL(%q) without a line = %q, want %q", remote, got, want[1])
		}
	}
}

func TestDiffURL(t *testing.T) {
	configured := []Pattern{{Host: "git.example.com", Diff: "https://git.example.com/{path}/-/compare/{from}...{to}"}}
	for remote, want := range map[string]string{
		"https://github.com/acme/control.git":  "https://github.com/acme/control/compare/a...b",
		"git@git.example.com:acme/control.git": "https://git.example.com/acme/control/-/compare/a...b",
		"/srv/control.git":                     "",
	} {
		if got := DiffURL(configured, remote, "a", "b"); got != want {
			t.Errorf("DiffURL(%q) = %q, want %q", remote, got, want)
		}
	}
	// What the entry leaves out has the default.
	if got := CommitURL(configured, "https://git.example.com/acme/control", "a"); got != "https://git.example.com/acme/control/commit/a" {
		t.Errorf("CommitURL = %q", got)
	}
	if got := DiffURL(nil, "https://github.com/acme/control", "", "b"); got != "" {
		t.Errorf("a diff from nothing = %q", got)
	}
}

func TestValidate(t *testing.T) {
	valid := Pattern{Host: "git.example.com", Commit: "https://git.example.com/{path}/{sha}"}
	if err := Validate([]Pattern{valid}); err != nil {
		t.Fatal(err)
	}
	for want, patterns := range map[string][]Pattern{
		"host":                     {{Host: "https://git.example.com", Commit: valid.Commit}},
		"more than once":           {valid, valid},
		"must set commit":          {{Host: "a.test"}},
		"diff must contain {to}":   {{Host: "a.test", Diff: "https://a.test/{from}"}},
		"must contain {sha}":       {{Host: "a.test", Commit: "https://a.test/{path}"}},
		"unknown placeholder":      {{Host: "a.test", Commit: "https://a.test/{repo}/{sha}"}},
		"file must contain {file}": {{Host: "a.test", Commit: valid.Commit, File: "https://a.test/{sha}"}},
		"placeholder {branch}":     {{Host: "a.test", Commit: valid.Commit, File: "https://a.test/{sha}/{file}/{branch}"}},
		"http or https":            {{Host: "a.test", Commit: "javascript:alert('{sha}')"}},
	} {
		if err := Validate(patterns); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate(%v) = %v, want an error containing %q", patterns, err, want)
		}
	}
}

func TestRepositoryLinksWithoutCredentials(t *testing.T) {
	for remote, want := range map[string][2]string{
		"https://github.com/acme/control.git":        {"github.com/acme/control", "https://github.com/acme/control"},
		"https://me:secret@git.example:8443/a/b.git": {"git.example/a/b", "https://git.example:8443/a/b"},
		"git@github.com:acme/control.git":            {"github.com/acme/control", "https://github.com/acme/control"},
		"ssh://git@git.example/acme/control.git":     {"git.example/acme/control", "https://git.example/acme/control"},
		`C:\repos\control`:                           {`C:\repos\control`, ""},
	} {
		if name, link := Repository(remote); name != want[0] || link != want[1] {
			t.Errorf("Repository(%q) = %q, %q, want %q", remote, name, link, want)
		}
	}
}
