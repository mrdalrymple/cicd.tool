package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/credentials"
	"app/internal/packagestore"
	"app/internal/product"
)

// stepDocker runs every step by looking at its text: "fail" fails, "write X"
// makes the file X, and "echo X" and "env X" print.
type stepDocker struct {
	source string
	images map[string]bool
	ran    []string
	// buildErr is what building an image fails with.
	buildErr error
}

func (d *stepDocker) ImageExists(_ context.Context, image string) (bool, error) {
	return d.images[image], nil
}
func (d *stepDocker) Build(_ context.Context, _, _, image string, _, _ map[string]string, live io.Writer) (string, error) {
	_, _ = io.WriteString(live, "STEP 1/1: FROM scratch\n")
	d.images[image] = d.buildErr == nil
	return "STEP 1/1: FROM scratch\n", d.buildErr
}
func (d *stepDocker) Tag(context.Context, string, string) error { return nil }
func (d *stepDocker) Push(context.Context, string, *build.RegistryLogin) (string, error) {
	return "", errors.New("a local build pushed an image")
}
func (d *stepDocker) CheckBuildReadiness(context.Context) error { return nil }
func (d *stepDocker) Start(_ context.Context, _, source, _ string) (string, error) {
	d.source = source
	return "container", nil
}
func (d *stepDocker) Exec(ctx context.Context, id, script string, live io.Writer) (string, error) {
	return d.ExecEnv(ctx, id, script, nil, live)
}
func (d *stepDocker) ExecEnv(_ context.Context, _, script string, env map[string]string, live io.Writer) (string, error) {
	var output bytes.Buffer
	to := io.MultiWriter(&output, live)
	for _, line := range strings.Split(script, "\n") {
		if marker := strings.Index(line, product.EnvPrefix+"STEP_STARTED"); marker >= 0 {
			_, _ = io.WriteString(to, "\n"+strings.SplitN(line[marker:], `\n`, 2)[0]+"\n")
			continue
		}
		command, argument, _ := strings.Cut(line, " ")
		switch command {
		case "write":
			d.ran = append(d.ran, line)
			if err := os.WriteFile(filepath.Join(d.source, argument), []byte("made"), 0o600); err != nil {
				return "", err
			}
		case "echo":
			_, _ = io.WriteString(to, argument+"\n")
		case "env":
			_, _ = io.WriteString(to, "value "+env[argument]+"\n")
		case "fail":
			_, _ = io.WriteString(to, "it broke\n\n"+product.EnvPrefix+"STEP_FAILED "+argument+"\n")
			return output.String(), errors.New("exit status")
		}
	}
	return output.String(), nil
}
func (d *stepDocker) ReleaseWorkspace(context.Context, string) error { return nil }
func (d *stepDocker) CollectOutbox(context.Context, string, []string) (string, error) {
	return "", nil
}
func (d *stepDocker) Remove(context.Context, string) error        { return nil }
func (d *stepDocker) EngineRunning(context.Context, string) error { return nil }
func (d *stepDocker) RemoveImage(_ context.Context, _, image string) (bool, error) {
	found := d.images[image]
	delete(d.images, image)
	return found, nil
}

// folderProject is a repository that is built, and the data folder it uses.
type folderProject struct {
	top, workspace string
	docker         *stepDocker
	env            map[string]string
}

func git(t *testing.T, folder string, args ...string) string {
	t.Helper()
	output, err := exec.Command("git", append([]string{"-C", folder, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, output)
	}
	return string(output)
}

func newFolderProject(t *testing.T, workspace, pipeline string) *folderProject {
	t.Helper()
	p := &folderProject{top: filepath.Join(t.TempDir(), "project"), workspace: workspace,
		docker: &stepDocker{images: map[string]bool{}}, env: map[string]string{}}
	p.write(t, product.PipelineFile, pipeline)
	p.write(t, "Dockerfile", "FROM scratch\n")
	p.write(t, "src/main", "1")
	git(t, p.top, "init", "-q")
	git(t, p.top, "add", "-A")
	git(t, p.top, "commit", "-q", "-m", "first")
	return p
}

func (p *folderProject) write(t *testing.T, name, content string) {
	t.Helper()
	file := filepath.Join(p.top, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (p *folderProject) build(t *testing.T, args ...string) (string, error) {
	t.Helper()
	options, err := parseBuildOptions(append([]string{p.top}, args...))
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = buildFolder(t.Context(), options, p.workspace, strings.NewReader(""), &output, testEnv(p.env), p.docker)
	return output.String(), err
}

func (p *folderProject) open(t *testing.T) *folderBuilds {
	t.Helper()
	builds, err := openFolderBuilds(p.workspace, false, testEnv(p.env))
	if err != nil || builds == nil {
		t.Fatalf("open the data folder: %v, %v", builds, err)
	}
	t.Cleanup(func() { builds.store.Close() })
	builds.docker = p.docker
	return builds
}

func wantText(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	rest := text
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		if !found {
			t.Fatalf("%s does not say %q (in this order):\n%s", what, part, text)
		}
		rest = after
	}
}

const libraryPipeline = `stages:
  compile:
    container: {dockerfile: Dockerfile}
    steps:
      - write lib.a
      - echo compiled
    outbox: [lib.a]
  sign:
    sign: {certificate: release, from: compile, files: [lib.a]}
  upload:
    container: {dockerfile: Dockerfile}
    credentials: [team/npm-token]
    steps: [env NPM_TOKEN]
packages:
  acme/lib: {version: "1.0", files: [{from: compile/lib.a, to: /}]}
  acme/signed: {version: "1.0", files: [{from: sign/lib.a, to: /}]}
`

func TestBuildShowsInboxStagesAndOutbox(t *testing.T) {
	t.Parallel()
	workspace := filepath.Join(t.TempDir(), "data")
	p := newFolderProject(t, workspace, libraryPipeline)
	p.write(t, "src/new", "not committed")
	before := git(t, p.top, "status", "--porcelain")
	out := filepath.Join(p.top, "out")
	text, err := p.build(t, "-o", out)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	wantText(t, "the output", text, "project", "uncommitted changes", "Pipeline  "+product.PipelineFile, "INBOX", "nothing",
		"[1/3]", "compile", "agent", "building the image", "STEP 1/1", "image built", "inbox", "nothing",
		"run     (1) write lib.a", "(2) echo compiled", "\n              compiled", "outbox  lib.a", "✓",
		"[2/3]", "sign", `skipped: signing with certificate "release" needs a control repo`,
		"[3/3]", "upload", "needs credential team/npm-token: set "+product.EnvCredentialNamespace+"TEAM_NPM_TOKEN", "--ask",
		"OUTBOX", "✓ acme/lib@1.0", "sha256:", "– acme/signed@1.0", "not made: needs stage sign", "Succeeded", "1 stage ran, 2 skipped", "Log")
	if strings.Contains(text, "\x1b") || strings.Contains(text, "STEP_STARTED") {
		t.Errorf("colors or markers in piped output:\n%q", text)
	}
	for _, name := range []string{"stages/compile/lib.a", "packages/acme/lib/lib.a"} {
		if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(name))); err != nil {
			t.Errorf("not copied: %v", err)
		}
	}
	if after := git(t, p.top, "status", "--porcelain"); after != before {
		t.Errorf("the repository changed from\n%s\nto\n%s", before, after)
	}
	// What the first build wrote is not part of the second, and is replaced.
	if text, err = p.build(t, "-o", out, "-q"); err != nil {
		t.Fatal(err)
	}
	wantText(t, "the quiet output", text, "image reused", "(2) echo compiled", "outbox")
	if strings.Contains(text, "\n              compiled") {
		t.Errorf("--quiet shows output:\n%s", text)
	}
	builds := p.open(t)
	runs, err := builds.store.Runs(t.Context(), "")
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	log, err := os.ReadFile(builds.logPath(runs[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, "the log of the quiet build", string(log), "INBOX", "              compiled", "Succeeded")

	if _, err := p.build(t, "-o", filepath.Join(p.top, "src")); err == nil || !strings.Contains(err.Error(), "no build put there") {
		t.Errorf("a folder with files of someone's: %v", err)
	}
}

func TestBuildEndsWithWhatFailed(t *testing.T) {
	t.Parallel()
	p := newFolderProject(t, filepath.Join(t.TempDir(), "data"), `stages:
  test:
    container: {dockerfile: Dockerfile}
    credentials: [team/npm-token]
    steps:
      - env NPM_TOKEN
      - fail 2 3
  after:
    container: {dockerfile: Dockerfile}
    inbox: {tested: test}
    steps: [echo never]
packages:
  acme/app: {version: "1", files: [{from: after/x, to: /}]}
`)
	p.env[product.EnvCredentialNamespace+"TEAM_NPM_TOKEN"] = "hunter2"
	text, err := p.build(t, "-q")
	if err == nil || err.Error() != "stage test failed in step 2 with exit status 3: fail 2 3" {
		t.Fatalf("error = %v\n%s", err, text)
	}
	wantText(t, "the output", text, "(2) fail 2 3", "              it broke", "✗ failed after", "after", "not run: an earlier stage failed",
		"not made: the build did not finish", "Failed", "1 stage ran, 1 not run")
	if strings.Contains(text, "value") {
		t.Errorf("--quiet shows the output of a step that passed:\n%s", text)
	}
	builds := p.open(t)
	runs, _ := builds.store.Runs(t.Context(), "")
	log, err := os.ReadFile(builds.logPath(runs[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, "the log", string(log), "value ***", "it broke", "exit status 3")
	if strings.Contains(string(log)+text, "hunter2") {
		t.Error("a credential was shown")
	}
}

func TestBuildSaysOnceWhyAnImageIsNotThere(t *testing.T) {
	t.Parallel()
	p := newFolderProject(t, filepath.Join(t.TempDir(), "data"), libraryPipeline)
	p.docker.buildErr = errors.New("docker build: STEP 1/1: FROM scratch")
	text, err := p.build(t, "-q")
	if err == nil || strings.Contains(err.Error(), "STEP") || !strings.Contains(err.Error(), "image of stage compile") {
		t.Errorf("error = %v", err)
	}
	if strings.Count(text, "STEP 1/1") != 1 {
		t.Errorf("the output of the image build is not there once:\n%s", text)
	}
}

func TestBuildsShareTheirPackagesAndCleanUp(t *testing.T) {
	t.Parallel()
	workspace := filepath.Join(t.TempDir(), "data")
	app := newFolderProject(t, workspace, `dependencies:
  lib: {package: acme/lib, version: "1.0"}
stages:
  link:
    container: {dockerfile: Dockerfile}
    inbox: {lib: dependency.lib}
    steps: [echo linked]
`)
	if _, err := app.build(t); err == nil || !strings.Contains(err.Error(), "needs acme/lib@1.0, which was not built on this machine") {
		t.Fatalf("without the package: %v", err)
	}
	lib := newFolderProject(t, workspace, libraryPipeline)
	lib.docker = app.docker
	if text, err := lib.build(t); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	text, err := app.build(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	wantText(t, "the output", text, "INBOX", "acme/lib@1.0", "sha256:", "lib  ← acme/lib@1.0")
	builds := lib.open(t)
	runs, err := builds.store.Runs(t.Context(), "")
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	// Older builds, and two versions of the package that no label points to, of
	// which the app used one.
	appRun, libRun := runs[0], runs[1]
	for index := range keptBuilds {
		old := libRun
		old.ID = fmt.Sprintf("%032x", index)
		old.StartedAt = libRun.StartedAt.Add(-time.Duration(index+1) * time.Hour)
		if err := builds.store.SaveRun(t.Context(), old); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(builds.artifacts(), old.ID), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := builds.packages.Load(t.Context(), "acme/lib")
	if err != nil {
		t.Fatal(err)
	}
	var unlabeled []packagestore.Entry
	for _, content := range []string{"used", "unused"} {
		files := t.TempDir()
		if err := os.WriteFile(filepath.Join(files, content), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		entry, err := builds.packages.Publish(t.Context(), packagestore.Publication{Package: "acme/lib", Repository: owner.Owner,
			Commit: libRun.Commit, RunID: libRun.ID, Source: files, Local: true})
		if err != nil {
			t.Fatal(err)
		}
		unlabeled = append(unlabeled, entry)
	}
	if err := builds.store.SaveRunPackage(t.Context(), build.RunPackage{RunID: appRun.ID, Role: build.PackageConsumed, Alias: "older",
		Package: "acme/lib", Selector: "0.9", Digest: unlabeled[0].Digest, Commit: unlabeled[0].Commit}); err != nil {
		t.Fatal(err)
	}
	if text, err := lib.build(t); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if _, err := builds.packages.Entry(t.Context(), "acme/lib", unlabeled[0].Name); err != nil {
		t.Errorf("a version that a kept build used is gone: %v", err)
	}
	if _, err := builds.packages.Entry(t.Context(), "acme/lib", unlabeled[1].Name); !errors.Is(err, packagestore.ErrNotFound) {
		t.Errorf("a version that nothing needs is still there: %v", err)
	}
	runs, err = builds.store.Runs(t.Context(), "")
	if err != nil || len(runs) != keptBuilds+1 {
		t.Fatalf("%d builds are left, %v; want %d and that of the app", len(runs), err, keptBuilds)
	}
	folders, err := os.ReadDir(builds.artifacts())
	if err != nil || len(folders) != keptBuilds+1 {
		t.Errorf("%d result folders are left (%v)", len(folders), err)
	}

	clean := func(p *folderProject, answer string, args ...string) string {
		t.Helper()
		options, err := parseBuildOptions(append([]string{"clean"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		known, err := builds.store.Repositories(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		chosen := known
		if p != nil {
			chosen = nil
			for _, repository := range known {
				if strings.EqualFold(filepath.Clean(repository.URL), realFolder(t, p.top)) {
					chosen = append(chosen, repository)
				}
			}
			if len(chosen) != 1 {
				t.Fatalf("%s is not among %+v", p.top, known)
			}
		}
		var output bytes.Buffer
		if err := builds.clean(t.Context(), chosen, known, options, strings.NewReader(answer), &output); err != nil {
			t.Fatal(err)
		}
		return output.String()
	}
	known, err := builds.store.Repositories(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, repository := range known {
		personal := credentials.Personal{Saved: builds.vault(repository.ID)}
		if err := personal.Save("team/npm-token", credentials.TypeToken, map[string]string{credentials.FieldToken: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if text := clean(lib, "n\n"); !strings.Contains(text, "Nothing was removed") {
		t.Errorf("after a no:\n%s", text)
	}
	text = clean(lib, "y\n")
	wantText(t, "the question", text, "10 builds", "package acme/lib, which project used", "1 stage image", "Continue?", "Removed.", "Saved credentials kept; add --credentials")
	if runs, _ := builds.store.Runs(t.Context(), ""); len(runs) != 1 {
		t.Errorf("%d builds are left, want that of the app", len(runs))
	}
	if names, _ := builds.packages.Names(t.Context()); len(names) != 0 {
		t.Errorf("packages left: %q", names)
	}
	if vaults, _ := builds.vaults(nil, true); len(vaults) != 2 {
		t.Errorf("credentials left: %q, want both", vaults)
	}
	wantText(t, "cleaning all", clean(nil, "", "--all", "--creds", "--yes"), "1 build", "The saved credentials of:", "Removed.")
	if vaults, _ := builds.vaults(nil, true); len(vaults) != 0 {
		t.Errorf("credentials left: %q", vaults)
	}
	if known, _ := builds.store.Repositories(t.Context()); len(known) != 0 || len(app.docker.images) != 0 {
		t.Errorf("left: repositories %+v, images %v", known, app.docker.images)
	}
}

func realFolder(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestBuildAfterTheRemoteChanged(t *testing.T) {
	t.Parallel()
	p := newFolderProject(t, filepath.Join(t.TempDir(), "data"), libraryPipeline)
	if text, err := p.build(t); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	const remote = "https://example.com/acme/lib"
	git(t, p.top, "remote", "add", "origin", remote)
	ran := len(p.docker.ran)
	_, err := p.build(t)
	if err == nil {
		t.Fatal("a package of another repository was replaced")
	}
	wantText(t, "the error", err.Error(), "acme/lib was made by", "project", p.workspace, "package transfer acme/lib", remote)
	if len(p.docker.ran) != ran {
		t.Error("steps ran before the package's owner was checked")
	}
	// The command that it names works.
	if text, err := runLocal(t, nil, "-w", p.workspace, "package", "transfer", "acme/lib", remote); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if text, err := p.build(t); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
}

func TestBuildFindsThePipeline(t *testing.T) {
	t.Parallel()
	workspace := filepath.Join(t.TempDir(), "data")
	p := newFolderProject(t, workspace, "stages:\n  one:\n    container: {dockerfile: Dockerfile}\n    steps: [echo from the default]\n")
	p.write(t, "src/other.yaml", "stages:\n  one:\n    container: {dockerfile: Dockerfile}\n    steps: [echo from the other]\n")
	top := p.top
	p.top = filepath.Join(top, "src")
	if text, err := p.build(t); err != nil || !strings.Contains(text, "from the default") {
		t.Errorf("in a folder below it: %v\n%s", err, text)
	}
	if text, err := p.build(t, "--file="+filepath.Join(top, "src", "other.yaml")); err != nil || !strings.Contains(text, "from the other") {
		t.Errorf("another file: %v\n%s", err, text)
	}
	if err := os.RemoveAll(filepath.Join(top, product.RepoDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.build(t); err == nil || strings.Count(err.Error(), product.RepoDir) != 2 || !strings.Contains(err.Error(), "-f") {
		t.Errorf("without a pipeline: %v, want both places and -f", err)
	}
}

func TestParseBuildOptions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		args string
		want string // part of the error
	}{
		{"a b", "one folder"}, {"--all", "unknown option"}, {"clean -q", "unknown option"}, {"-f", "requires a value"},
		{"--ask=yes", "takes no value"}, {"clean x --all", "not both"}, {"--nope", "build --help"},
	} {
		if _, err := parseBuildOptions(strings.Fields(test.args)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%q: %v, want %q", test.args, err, test.want)
		}
	}
	options, err := parseBuildOptions(strings.Fields("dir -f x.yaml --stage a --stage=b -o out -q --ask"))
	if err != nil || options.folder != "dir" || options.pipelineFile != "x.yaml" || len(options.stages) != 2 || options.output != "out" || !options.quiet || !options.ask {
		t.Errorf("options = %+v, %v", options, err)
	}
	if options, err := parseBuildOptions([]string{"./clean"}); err != nil || options.action != "" || options.folder != "./clean" {
		t.Errorf("a folder called clean: %+v, %v", options, err)
	}
}

func TestFolderWorkspaceIsTheUsersUnlessNamed(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	env := map[string]string{"LOCALAPPDATA": data, "XDG_DATA_HOME": data, "HOME": data, product.EnvWorkspace: "server"}
	got, err := folderWorkspace("", testEnv(env))
	if err != nil || filepath.Base(got) != product.Name || !strings.HasPrefix(got, data) {
		t.Errorf("default = %q, %v", got, err)
	}
	named := filepath.Join(data, "named")
	env[product.EnvBuildWorkspace] = named
	if got, err := folderWorkspace("", testEnv(env)); err != nil || got != named {
		t.Errorf("from the environment = %q, %v", got, err)
	}
	if got, err := folderWorkspace(filepath.Join(data, "flag"), testEnv(env)); err != nil || filepath.Base(got) != "flag" {
		t.Errorf("from the flag = %q, %v", got, err)
	}
}

func TestAskingForCredentials(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	environment := map[string]string{product.EnvCredentialNamespace + "TEAM_GIVEN": "x"}
	personal := credentials.Personal{Lookup: testEnv(environment), Saved: credentials.OpenStore(workspace, "one",
		credentials.KeySource{KeyFile: filepath.Join(workspace, "master.key"), Strict: true, Lookup: testEnv(nil)})}
	var asked []string
	answer := func(answers ...string) asker {
		asked = nil
		return func(_ context.Context, prompt string, hidden bool) (string, error) {
			if len(answers) == 0 {
				t.Fatalf("asked too much: %q", append(asked, prompt))
			}
			if hidden != strings.Contains(prompt, "(hidden)") {
				t.Errorf("%q hidden = %v", prompt, hidden)
			}
			asked = append(asked, prompt)
			next := answers[0]
			answers = answers[1:]
			return next, nil
		}
	}
	names := []string{"team/login", "team/given", "team/token"}
	if err := askEach(t.Context(), personal, names, answer("", "?", "l", "me", "secret", "t", "", "value"), io.Discard); err != nil {
		t.Fatal(err)
	}
	// Enter keeps what is saved.
	if err := askEach(t.Context(), personal, names, answer("", "t", "new"), io.Discard); err != nil {
		t.Fatal(err)
	}
	wantText(t, "the first question", asked[0], "a login is saved", "Enter keeps it")
	env, err := personal.StageEnv(credentials.Consumer{}, names)
	if err != nil || env["LOGIN_USERNAME"] != "me" || env["LOGIN_PASSWORD"] != "secret" || env["TOKEN"] != "new" || env["GIVEN"] != "x" {
		t.Errorf("credentials = %v, %v", env, err)
	}
	if _, err := terminalAsker(strings.NewReader("t\n"), io.Discard); err == nil || !strings.Contains(err.Error(), "needs a terminal") {
		t.Errorf("asking where nobody can type: %v", err)
	}
}

func TestCredentialsAreNotSavedWhereGitWouldAddThem(t *testing.T) {
	t.Parallel()
	p := newFolderProject(t, "", "stages: {}\n")
	data := filepath.Join(p.top, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	vault := credentials.OpenStore(data, "one", credentials.KeySource{KeyFile: filepath.Join(data, "master.key"), Strict: true})
	err := checkVaultIsPrivate(t.Context(), vault, data)
	if err == nil {
		t.Fatal("saving was allowed")
	}
	wantText(t, "the error", err.Error(), ".gitignore", "/data/credentials-one.json", "/data/master.key")
	p.write(t, ".gitignore", "/data/\n")
	if err := checkVaultIsPrivate(t.Context(), vault, data); err != nil {
		t.Errorf("ignored by Git: %v", err)
	}
	if err := checkVaultIsPrivate(t.Context(), vault, t.TempDir()); err != nil {
		t.Errorf("outside a repository: %v", err)
	}
}

func TestPrintableKeepsTheTerminalAsItIs(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ text, colored, plain string }{
		{"10%\r50%\r100%\r", "100%", "100%"},
		{"\x1b[31mred\x1b[0m \x1b[2Kx\x1b[1A", "\x1b[31mred\x1b[0m x", "red x"},
		{"\x1b]0;title\x07a\tb\x07\x00", "a\tb", "a\tb"},
	} {
		if got := printable(test.text, true); got != test.colored {
			t.Errorf("in color: %q, want %q", got, test.colored)
		}
		if got := printable(test.text, false); got != test.plain {
			t.Errorf("plain: %q, want %q", got, test.plain)
		}
	}
}
