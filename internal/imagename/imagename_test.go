package imagename

import (
	"regexp"
	"strings"
	"testing"
)

func TestRepositoryPath(t *testing.T) {
	for input, want := range map[string]string{
		"https://github.com/mrdalrymple/tool.project-app": "mrdalrymple/tool.project-app",
		"https://github.com/Acme/My_Tool.git/":            "acme/my_tool",
		"git@github.com:acme/tool.git":                    "acme/tool",
		"ssh://git@host.example:22/group/sub/tool":        "group/sub/tool",
		"https://host.example/acme/.github":               "acme/github",
		"https://host.example/acme/a%20b..c":              "acme/a-b-c",
		"/srv/repos/Local Tool.git":                       "local-tool",
	} {
		got, err := RepositoryPath(input)
		if err != nil || got != want {
			t.Errorf("RepositoryPath(%q) = %q, %v; want %q", input, got, err, want)
		}
		if err := ValidatePath(got); err != nil {
			t.Errorf("RepositoryPath(%q) is not a valid path: %v", input, err)
		}
	}
	if _, err := RepositoryPath("https://host.example/"); err == nil {
		t.Error("expected an error for a URL without a path")
	}
}

func TestDockerfileName(t *testing.T) {
	for input, want := range map[string]string{
		"Dockerfile":                 "dockerfile",
		"Dockerfile.linux":           "linux",
		"ci.Dockerfile":              "ci",
		"docker/gcc/Dockerfile":      "docker-gcc",
		"./build/Dockerfile.Windows": "build-windows",
		"tools/builder":              "tools-builder",
	} {
		if got := DockerfileName(input); got != want {
			t.Errorf("DockerfileName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestReferences(t *testing.T) {
	hash := "6f02c1e39a12ffffffff"
	for _, test := range []struct {
		prefix, layout, platform, reference, latest string
	}{
		{"images", "", "linux/amd64", "images/acme/tool/linux:linux-amd64-6f02c1e39a12", "images/acme/tool/linux:latest-linux-amd64"},
		{"images", "", "", "images/acme/tool/linux:6f02c1e39a12", "images/acme/tool/linux:latest"},
		{"ghcr.io/org", "flat", "", "ghcr.io/org/acme_tool_linux:6f02c1e39a12", "ghcr.io/org/acme_tool_linux:latest"},
		{"docker.io/me", "", "linux/amd64", "me/acme_tool_linux:linux-amd64-6f02c1e39a12", "me/acme_tool_linux:latest-linux-amd64"},
		{"docker.io/me/ci", "single", "linux/amd64", "me/ci:acme_tool_linux-linux-amd64-6f02c1e39a12", "me/ci:acme_tool_linux-latest-linux-amd64"},
		{"registry.example/ci", "single", "", "registry.example/ci:acme_tool_linux-6f02c1e39a12", "registry.example/ci:acme_tool_linux-latest"},
	} {
		layout, err := ResolveLayout(test.prefix, test.layout)
		if err != nil {
			t.Errorf("ResolveLayout(%q, %q): %v", test.prefix, test.layout, err)
			continue
		}
		location := Location{Prefix: test.prefix, Layout: layout, RepositoryPath: "acme/tool"}
		got, err := location.Reference("linux", test.platform, hash)
		if err != nil || got != test.reference {
			t.Errorf("Reference = %q, %v; want %q", got, err, test.reference)
		}
		got, err = location.Latest("linux", test.platform)
		if err != nil || got != test.latest {
			t.Errorf("Latest = %q, %v; want %q", got, err, test.latest)
		}
	}
	for _, location := range []Location{
		{Prefix: strings.Repeat("a", 260), Layout: Nested, RepositoryPath: "acme/tool"},
		{Prefix: "images", Layout: Single, RepositoryPath: strings.Repeat("a", 130)},
	} {
		if _, err := location.Reference("linux", "", hash); err == nil {
			t.Errorf("expected a length error for layout %s", location.Layout)
		}
	}
}

// The joiner is reserved, so a repository and name split in different places
// cannot produce the same reference, and Docker Hub accepts the result.
func TestFlatNamesAreUnambiguousAndValidOnDockerHub(t *testing.T) {
	hub := regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	seen := map[string]string{}
	for _, test := range [][2]string{
		{"owner/acme", "project-app.linux"},
		{"owner/acme.project-app", "linux"},
		{"owner/acme_project", "app__linux"},
		{"owner/acme", "project_app--linux"},
	} {
		location := Location{Prefix: "r.example", Layout: Flat, RepositoryPath: test[0]}
		reference, err := location.Reference(test[1], "", strings.Repeat("a", 12))
		if err != nil {
			t.Fatal(err)
		}
		repository := strings.TrimPrefix(strings.Split(reference, ":")[0], "r.example/")
		if !hub.MatchString(repository) {
			t.Errorf("%v: %q is not a Docker Hub repository name", test, repository)
		}
		if other, taken := seen[repository]; taken {
			t.Errorf("%v and %s share %q", test, other, repository)
		}
		seen[repository] = test[0] + " " + test[1]
	}
}

func TestResolveLayoutRejectsWhatCannotWork(t *testing.T) {
	for _, test := range [][2]string{
		{"images", "deep"},
		{"Acme", ""},
		{"docker.io/me", "nested"},
		{"docker.io", ""},
		{"docker.io/me/ci", ""},
		{"docker.io/me", "single"},
		{"registry.example", "single"},
	} {
		if _, err := ResolveLayout(test[0], test[1]); err == nil {
			t.Errorf("ResolveLayout(%q, %q) succeeded", test[0], test[1])
		}
	}
}

func TestValidatePrefix(t *testing.T) {
	for _, valid := range []string{"images", "acme/ci", "ghcr.io/acme/ci", "localhost:5000", "Registry.example:443/ci"} {
		if err := ValidatePrefix(valid); err != nil {
			t.Errorf("ValidatePrefix(%q): %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "Acme", "ghcr.io/Acme", "ghcr.io/", "/acme", "ghcr.io/acme:tag"} {
		if err := ValidatePrefix(invalid); err == nil {
			t.Errorf("ValidatePrefix(%q) succeeded", invalid)
		}
	}
}
