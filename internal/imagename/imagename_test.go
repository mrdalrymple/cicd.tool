package imagename

import (
	"strings"
	"testing"
)

func TestRepositoryPath(t *testing.T) {
	for input, want := range map[string]string{
		"https://github.com/mrdalrymple/cicd.project-app": "mrdalrymple/cicd.project-app",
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
	for _, test := range []struct{ platform, reference, latest string }{
		{"linux/amd64", "cicd/acme/tool/linux:linux-amd64-6f02c1e39a12", "cicd/acme/tool/linux:latest-linux-amd64"},
		{"", "cicd/acme/tool/linux:6f02c1e39a12", "cicd/acme/tool/linux:latest"},
	} {
		got, err := Reference("cicd/acme/tool", "linux", test.platform, hash)
		if err != nil || got != test.reference {
			t.Errorf("Reference = %q, %v; want %q", got, err, test.reference)
		}
		got, err = Latest("cicd/acme/tool", "linux", test.platform)
		if err != nil || got != test.latest {
			t.Errorf("Latest = %q, %v; want %q", got, err, test.latest)
		}
	}
	if _, err := Reference(strings.Repeat("a", 260), "linux", "", hash); err == nil {
		t.Error("expected an error for an over-long image name")
	}
}

func TestValidatePrefix(t *testing.T) {
	for _, valid := range []string{"cicd", "acme/ci", "ghcr.io/acme/ci", "localhost:5000", "Registry.example:443/ci"} {
		if err := ValidatePrefix(valid); err != nil {
			t.Errorf("ValidatePrefix(%q): %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "Acme", "ghcr.io/Acme", "ghcr.io/", "/cicd", "docker.io/acme", "ghcr.io/acme:tag"} {
		if err := ValidatePrefix(invalid); err == nil {
			t.Errorf("ValidatePrefix(%q) succeeded", invalid)
		}
	}
}
