package pipeline

import (
	"strings"
	"testing"
)

func TestLoadParsesExecutableStagesAndPackageMappings(t *testing.T) {
	input := `
stages:
  package:
    container:
      dockerfile: build/Dockerfile
      context: .
    inbox:
      binaries: build
    steps:
      - ./package.sh
    outbox:
      - dist/*
  build:
    container:
      dockerfile: build/Dockerfile
      context: .
    steps:
      - ./build.sh
    outbox:
      - app
packages:
  acme/app:
    version: "1.0"
    files:
      - from: build/app
        to: /
`
	spec, order, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "build" || order[1] != "package" {
		t.Fatalf("stage order = %v", order)
	}
	if got := spec.Stages["package"].Inbox["binaries"]; got != "build" {
		t.Fatalf("package inbox = %q", got)
	}
	if spec.Stages["build"].Dockerfile != "build/Dockerfile" ||
		spec.Packages["acme/app"].Files[0].From != "build/app" ||
		spec.Packages["acme/app"].Files[0].To != "/" {
		t.Fatalf("parsed pipeline = %#v", spec)
	}
}

func TestValidateOrdersStagesByInboxDependencies(t *testing.T) {
	input := `
stages:
  packaging:
    inbox:
      installer: installer
      binaries: build
  installer:
    inbox:
      binaries: build
  build:
    outbox:
      - app
`
	order, err := Validate(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	positions := make(map[string]int, len(order))
	for i, name := range order {
		positions[name] = i
	}
	if !(positions["build"] < positions["installer"] && positions["installer"] < positions["packaging"]) {
		t.Fatalf("dependency order = %v, want build before installer before packaging", order)
	}
}

func TestValidateReportsMissingInboxStage(t *testing.T) {
	input := `
stages:
  package:
    inbox:
      binaries: compile
`
	_, err := Validate(strings.NewReader(input))
	if err == nil || !strings.Contains(err.Error(), `stage "package" inbox "binaries" references unknown stage "compile"`) {
		t.Fatalf("Validate error = %v, want missing-stage error", err)
	}
}

func TestValidateReportsDependencyCycles(t *testing.T) {
	input := `
stages:
  first:
    inbox:
      from-second: second
  second:
    inbox:
      from-first: first
`
	_, err := Validate(strings.NewReader(input))
	if err == nil || !strings.Contains(err.Error(), "stage dependency cycle") {
		t.Fatalf("Validate error = %v, want cycle error", err)
	}
}

func TestValidateDoesNotRelyOnStageDeclarationOrder(t *testing.T) {
	input := `
stages:
  consumer:
    inbox:
      input: producer
  independent:
  producer:
`
	order, err := Validate(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	positions := make(map[string]int, len(order))
	for i, name := range order {
		positions[name] = i
	}
	if positions["producer"] > positions["consumer"] {
		t.Fatalf("dependency order = %v, producer must precede consumer", order)
	}
	if len(order) != 3 {
		t.Fatalf("got %d stages, want all 3: %v", len(order), order)
	}
}

func TestValidateRejectsListInboxSyntax(t *testing.T) {
	input := `
stages:
  consumer:
    inbox:
      - producer
  producer:
`
	_, err := Validate(strings.NewReader(input))
	if err == nil || !strings.Contains(err.Error(), "inbox must map aliases") {
		t.Fatalf("Validate error = %v, want inbox mapping error", err)
	}
}

func TestValidateAcceptsDeclaredPackageInboxReference(t *testing.T) {
	input := `
dependencies:
  shared:
    package: example/shared
    version: "1.0"
stages:
  build:
    inbox:
      library: dependency.shared
`
	if _, err := Validate(strings.NewReader(input)); err != nil {
		t.Fatalf("Validate rejected declared package dependency: %v", err)
	}
}

func TestLoadParsesAndValidatesStagePlatform(t *testing.T) {
	input := `
stages:
  build:
    container:
      dockerfile: build/Dockerfile
      platform: windows/amd64
`
	spec, _, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Stages["build"].Platform != "windows/amd64" {
		t.Fatalf("platform = %q, want windows/amd64", spec.Stages["build"].Platform)
	}
	input = strings.Replace(input, "windows/amd64", "solar/amd64", 1)
	if _, _, err := Load(strings.NewReader(input)); err == nil {
		t.Fatal("Load accepted an unsupported platform operating system")
	}
}

func TestContainerNameReplacesDerivedImageNameAndIsValidated(t *testing.T) {
	document := func(name string) string {
		return "stages:\n  build:\n    container:\n      dockerfile: Dockerfile\n      name: " + name + "\n"
	}
	spec, _, err := Load(strings.NewReader(document("toolchain")))
	if err != nil || spec.Stages["build"].Name != "toolchain" {
		t.Fatalf("Load = %#v, %v", spec, err)
	}
	for _, name := range []string{"Toolchain", "a/b", "tool:1", "-tool"} {
		if _, err := Validate(strings.NewReader(document(`"` + name + `"`))); err == nil {
			t.Errorf("container.name %q was accepted", name)
		}
	}
}

func TestValidateRejectsDifferentDockerfilesUnderOneImageName(t *testing.T) {
	document := func(first, second string) string {
		return "stages:\n  a:\n    container: {" + first + "}\n  b:\n    container: {" + second + "}\n"
	}
	for _, clash := range [][2]string{
		{"dockerfile: one/Dockerfile, name: tools", "dockerfile: two/Dockerfile, name: tools"},
		{"dockerfile: docker/gcc/Dockerfile", "dockerfile: docker-gcc/Dockerfile"},
		{"dockerfile: Dockerfile.linux", "dockerfile: other/Dockerfile, name: linux"},
	} {
		_, err := Validate(strings.NewReader(document(clash[0], clash[1])))
		if err == nil || !strings.Contains(err.Error(), "container.name") {
			t.Errorf("Validate(%q) error = %v, want an image name clash", clash, err)
		}
	}
	for _, distinct := range [][2]string{
		{"dockerfile: Dockerfile", "dockerfile: ./Dockerfile"},
		{"dockerfile: one/Dockerfile, name: tools, platform: linux/amd64", "dockerfile: two/Dockerfile, name: tools, platform: windows/amd64"},
		{"dockerfile: Dockerfile", "dockerfile: Dockerfile, name: other"},
	} {
		if _, err := Validate(strings.NewReader(document(distinct[0], distinct[1]))); err != nil {
			t.Errorf("Validate(%q): %v", distinct, err)
		}
	}
}

func TestPackagesAndDependenciesAreValidated(t *testing.T) {
	const stages = "stages:\n  build:\n    container: {dockerfile: Dockerfile}\n"
	valid := stages + "dependencies:\n  lib: {package: acme/lib, version: \"commit:0123abc\"}\n" +
		"packages:\n  acme/app: {files: [{from: build/app, to: /}]}\n"
	spec, _, err := Load(strings.NewReader(valid))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Dependencies["lib"].Package != "acme/lib" || len(spec.Packages["acme/app"].Files) != 1 {
		t.Fatalf("parsed pipeline = %#v", spec)
	}
	for section, want := range map[string]string{
		"artifacts: {release: {package: acme/app}}":                                         "declare packages:",
		"packages: {release: {files: [{from: build/app}]}}":                                 "namespace/name",
		"packages: {acme/app: {package: acme/app, files: [{from: build/app}]}}":             `unknown key "package"`,
		"packages: {acme/app: {version: \"${{ build.version }}\", files: [{from: build}]}}": "version",
		"packages: {acme/app: {files: []}}":                                                 "at least one file",
		"packages: {acme/app: {files: [{from: other/app}]}}":                                `unknown stage "other"`,
		"dependencies: {lib: {package: acme/lib}}":                                          "version",
		"dependencies: {lib: {package: lib, version: \"1\"}}":                               "namespace/name",
		"dependencies: {lib: {package: acme/lib, version: \"sha256:12\"}}":                  "64-character",
	} {
		if _, err := Validate(strings.NewReader(stages + section + "\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate(%q) error = %v, want %q", section, err, want)
		}
	}
}

func TestLoadReadsStageCredentialsAsStoreAndIDAndRejectsBadOnes(t *testing.T) {
	const stage = `stages:
  publish:
    container: {dockerfile: Dockerfile}
    credentials: %s
    steps: [./publish.sh]
`
	spec, _, err := Load(strings.NewReader(strings.Replace(stage, "%s", "[team/artifactory-publish, vault/kube]", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.Stages["publish"].Credentials; len(got) != 2 || got[0] != "team/artifactory-publish" || got[1] != "vault/kube" {
		t.Fatalf("credentials = %v", got)
	}
	for _, bad := range []string{"[t/a, t/a]", "['has space/x']", "['a/b/c']", "[artifactory-publish]", "['t/']", "['/x']"} {
		if _, _, err := Load(strings.NewReader(strings.Replace(stage, "%s", bad, 1))); err == nil {
			t.Errorf("credentials %s accepted", bad)
		}
	}
}

func TestLoadReadsVersioningFile(t *testing.T) {
	const stages = "stages:\n  build:\n    container: {dockerfile: Dockerfile}\n"
	spec, _, err := Load(strings.NewReader("versioning:\n  file: build/VERSION\n" + stages))
	if err != nil {
		t.Fatal(err)
	}
	if spec.VersionFile != "build/VERSION" {
		t.Fatalf("VersionFile = %q", spec.VersionFile)
	}
	spec, _, err = Load(strings.NewReader(stages))
	if err != nil || spec.VersionFile != "" {
		t.Fatalf("without versioning: VersionFile = %q, %v", spec.VersionFile, err)
	}
	for input, want := range map[string]string{
		"versioning: {}\n":                 "versioning.file",
		"versioning: {file: ../VERSION}\n": "must not escape",
		"versioning: {path: VERSION}\n":    "not found",
	} {
		if _, _, err := Load(strings.NewReader(input + stages)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Load(%q) error = %v, want %q", input, err, want)
		}
	}
}

func TestStageNeedsNamesEachUpstreamStageOnce(t *testing.T) {
	for want, stage := range map[string]Stage{
		"":    {Inbox: map[string]string{"lib": "dependency.lib"}},
		"a b": {Inbox: map[string]string{"x": "b", "y": "a", "z": "b", "lib": "dependency.lib"}},
		"app": {Sign: &Sign{From: "app"}},
	} {
		if got := stage.Needs(); got == nil || strings.Join(got, " ") != want {
			t.Errorf("needs %q, want %q", got, want)
		}
	}
}
