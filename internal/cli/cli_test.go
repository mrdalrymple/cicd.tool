package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/credentials"
	"app/internal/execution"
	"app/internal/localdata"
	"app/internal/product"
	"app/internal/web"
)

func TestLogWorkerReadinessSeparatesUnavailableDiagnostic(t *testing.T) {
	var output bytes.Buffer
	logWorkerReadiness(&output, "worker-1", errors.New("Docker daemon is unavailable"))

	const want = "[worker] Build worker worker-1 cannot run builds.\n" +
		"[worker]   Docker daemon is unavailable\n"
	if output.String() != want {
		t.Fatalf("worker readiness log = %q, want %q", output.String(), want)
	}
}

func TestWorkerHealthReporterPersistsReadiness(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var output bytes.Buffer
	reporter := &workerHealthReporter{store: store, workerID: "worker-1", out: &output}
	reporter.set(build.WorkerStateUnavailable, "Docker daemon is unavailable")

	stats, err := store.BuildOperationalStats(ctx, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Workers) != 1 || stats.Workers[0].WorkerID != "worker-1" ||
		stats.Workers[0].Status != build.WorkerStateUnavailable ||
		stats.Workers[0].Detail != "Docker daemon is unavailable" || !stats.Workers[0].Reporting {
		t.Fatalf("worker health = %+v; want current Docker-unavailable state", stats.Workers)
	}
	if output.Len() != 0 {
		t.Fatalf("health reporter output = %q; want no reporting error", output.String())
	}
}

func TestStartupHelpPrintsUsageAndOptions(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"--help"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), product.Name+" -w <workspace> [--local] [--control-repo PATH]") ||
		!strings.Contains(output.String(), "--control-repo") ||
		!strings.Contains(output.String(), product.Name+" -w <workspace> serve [components...] [flags]") {
		t.Fatalf("help output does not describe startup options: %q", output.String())
	}
}

func TestServeHelpListsServerCommands(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"serve", "--help"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		product.Name + " serve [ui] [packages] [status] [webhook] [poll] [worker] [maintenance] [flags]",
		"With no components, all available components are started",
		"internal_credentials.webhook_secret",
		"All HTTP components share --addr",
		"--workspace PATH",
		"--poll-interval DURATION",
		"--worker-concurrency N",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("serve help output %q does not include %q", output.String(), expected)
		}
	}
}

func TestServeSubcommandHelp(t *testing.T) {
	for _, command := range []string{"ui", "status", "webhook", "poll", "worker", "maintenance"} {
		t.Run(command, func(t *testing.T) {
			var output bytes.Buffer
			if err := Run([]string{"serve", command, "--help"}, strings.NewReader(""), &output, nil); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "Usage:\n  "+product.Name+" serve [ui]") {
				t.Fatalf("help output = %q, want serve usage for %s", output.String(), command)
			}
		})
	}
}

func TestServeComponentSelectionDefaultsToAllOrUsesExactSet(t *testing.T) {
	all, err := parseServeOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.components) != 7 || !all.components["packages"] || !all.components["maintenance"] {
		t.Fatalf("default components = %v, want all seven components", all.components)
	}
	if !all.allComponents {
		t.Fatal("no component selection should use default-all behavior")
	}
	// The secret comes only from the control repo's internal_credentials.
	resolveWith := func(settings credentialDefiner, env map[string]string) func() (string, error) {
		live := liveCredentials(t.TempDir(), settings, testEnv(env), nil)
		return func() (string, error) { return webhookSecret(live, settings) }
	}
	named := fakeSettings{
		cfg: credentials.Config{Stores: []credentials.StoreDefinition{{
			Name: "vars", Type: credentials.StoreEnv, Use: credentials.UseInternal,
			Credentials: map[string]credentials.Credential{"hook": {Type: credentials.TypeToken, Refs: map[string]string{"token": "HOOK_SECRET"}}},
		}}},
		internal: controlrepo.InternalCredentials{WebhookSecret: ref("vars", "hook")},
	}
	skipped, reason, err := configureServeWebhook(all, resolveWith(nil, nil))
	if err != nil || !skipped || all.components["webhook"] || reason == nil || !strings.Contains(reason.Error(), "internal_credentials.webhook_secret") {
		t.Fatalf("default webhook without a secret: skipped=%t components=%v err=%v", skipped, all.components, err)
	}

	selected, err := parseServeOptions([]string{"poll", "--addr", "127.0.0.1:9000", "webhook"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected.components) != 2 || !selected.components["poll"] || !selected.components["webhook"] {
		t.Fatalf("selected components = %v, want only poll and webhook", selected.components)
	}
	if selected.addr != "127.0.0.1:9000" {
		t.Fatalf("shared address = %q", selected.addr)
	}
	if _, _, err := configureServeWebhook(selected, resolveWith(named, nil)); err == nil ||
		!strings.Contains(err.Error(), "HOOK_SECRET") || !strings.Contains(err.Error(), "webhook secret is unavailable") {
		t.Fatalf("explicit webhook without a secret error = %v", err)
	}
	skipped, _, err = configureServeWebhook(selected, resolveWith(named, map[string]string{"HOOK_SECRET": "configured-secret"}))
	if err != nil || skipped || !selected.components["webhook"] || selected.webhookSecret != "configured-secret" {
		t.Fatalf("explicit webhook with a secret: skipped=%t components=%v err=%v", skipped, selected.components, err)
	}

	if _, err := parseServeOptions([]string{"poll", "poll"}); err == nil {
		t.Fatal("duplicate component selection should fail")
	}
	if _, err := parseServeOptions([]string{"pol"}); err == nil || !strings.Contains(err.Error(), "unknown serve component") {
		t.Fatalf("unknown component error = %v", err)
	}
}

func TestServeMuxMountsStatusAndWebhookAlongsideUI(t *testing.T) {
	options := &serveOptions{
		components:    map[string]bool{"ui": true, "status": true, "webhook": true},
		statusSurface: web.StatusBoth,
	}
	ui := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte("ui:" + request.URL.Path))
	})
	status := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte("status:" + request.URL.Path))
	})
	webhook := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte("webhook"))
	})
	handler := composeServeMux(options, ui, nil, status, webhook)

	for path, expected := range map[string]string{
		"/":                 "ui:/",
		"/api/repositories": "ui:/api/repositories",
		"/status":           "status:/status",
		"/api/status":       "status:/api/status",
		"/activity":         "status:/activity",
		"/api/activity":     "status:/api/activity",
		"/healthz":          "ui:/healthz",
		"/info/":            "ui:/info/",
		"/github/webhook":   "webhook",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || response.Body.String() != expected {
			t.Errorf("%s response = %d %q, want %q", path, response.Code, response.Body.String(), expected)
		}
	}
}

func TestServeMuxRedirectsAStatusOnlyServerToThePage(t *testing.T) {
	options := &serveOptions{
		components:    map[string]bool{"status": true},
		statusSurface: web.StatusBoth,
	}
	handler := composeServeMux(options, nil, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusTemporaryRedirect || response.Header().Get("Location") != "/status" {
		t.Fatalf("root response = %d with location %q, want redirect to the status page", response.Code, response.Header().Get("Location"))
	}
}

func TestServeMuxRoutesPackagePaths(t *testing.T) {
	named := func(name string) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(name))
		})
	}
	options := &serveOptions{statusSurface: web.StatusBoth}
	together := composeServeMux(options, named("ui"), named("packages"), nil, nil)
	alone := composeServeMux(options, nil, named("packages"), nil, nil)
	for _, test := range []struct {
		handler    http.Handler
		path, want string
	}{
		{together, "/", "ui"}, {together, "/assets/app.js", "ui"}, {together, "/healthz", "ui"},
		{together, "/packages", "packages"}, {together, "/packages/acme/lib", "packages"},
		{together, "/api/packages", "packages"}, {together, "/api/packages/acme/lib", "packages"},
		{alone, "/packages", "packages"}, {alone, "/assets/app.js", "packages"}, {alone, "/healthz", "packages"},
	} {
		response := httptest.NewRecorder()
		test.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Body.String() != test.want {
			t.Errorf("%s = %d %q, want %q", test.path, response.Code, response.Body.String(), test.want)
		}
	}
	response := httptest.NewRecorder()
	alone.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Header().Get("Location") != "/packages" {
		t.Errorf("packages-only root = %d %q", response.Code, response.Header().Get("Location"))
	}
}

func TestPackagesCommandIsNotTheServeComponent(t *testing.T) {
	var output bytes.Buffer
	err := Run([]string{"package", "--help"}, strings.NewReader(""), &output, nil)
	if err != nil && strings.Contains(err.Error(), "serve") {
		t.Fatalf("package command redirected to serve: %v", err)
	}
}

func TestServersRequireServeGroup(t *testing.T) {
	for _, command := range []string{"ui", "webhook", "poll", "worker"} {
		err := Run([]string{command}, strings.NewReader(""), &bytes.Buffer{}, nil)
		if err == nil || !strings.Contains(err.Error(), product.Name+" serve "+command) {
			t.Errorf("Run(%q) error = %v, want serve-group guidance", command, err)
		}
	}
}

func TestServeStatusUsesWorkspaceResolution(t *testing.T) {
	err := Run([]string{"serve", "status"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("Run error = %v, want required-workspace error", err)
	}
}

func TestServeStatusStartsWithoutControlRepoSetup(t *testing.T) {
	workspace := t.TempDir()
	var output bytes.Buffer
	err := Run([]string{"serve", "status", "--workspace", workspace, "--addr", "invalid-address"}, strings.NewReader(""), &output, nil)
	if err == nil || !strings.Contains(err.Error(), "missing port in address") {
		t.Fatalf("Run error = %v, want listener address error", err)
	}
	if !strings.Contains(output.String(), "[status] "+product.DisplayName+" status page: http://invalid-address/status") ||
		strings.Contains(output.String(), "Control repo") {
		t.Fatalf("serve status output = %q; want startup without control-repo setup", output.String())
	}
	if _, err := os.Stat(filepath.Join(workspace, localdata.DatabaseFile)); err != nil {
		t.Fatalf("serve status did not initialize/open the workspace database: %v", err)
	}
}

func TestServeStatusUIRequiresAPIEndpoint(t *testing.T) {
	err := Run([]string{"serve", "status", "--status-surface", "page", "-w", "workspace"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "--status-api-url must be an absolute http(s) URL") {
		t.Fatalf("Run error = %v, want required status API error", err)
	}
}

func TestServeStatusUIUsesRemoteAPIWithoutOpeningWorkspaceDatabase(t *testing.T) {
	workspace := t.TempDir()
	var output bytes.Buffer
	err := Run([]string{
		"serve", "status", "--status-surface", "page",
		"--status-api-url", "http://127.0.0.1:8081/api/status",
		"--workspace", workspace, "--addr", "invalid-address",
	}, strings.NewReader(""), &output, nil)
	if err == nil || !strings.Contains(err.Error(), "missing port in address") {
		t.Fatalf("Run error = %v, want listener address error", err)
	}
	if !strings.Contains(output.String(), product.DisplayName+" status page:") {
		t.Fatalf("UI-only startup output = %q", output.String())
	}
	if _, err := os.Stat(filepath.Join(workspace, localdata.DatabaseFile)); !os.IsNotExist(err) {
		t.Fatalf("UI-only mode database stat error = %v, want database not created", err)
	}
}

func TestServeStatusUpstreamTokenRequiresHTTPSAndLocalAuth(t *testing.T) {
	lookup := testEnv(map[string]string{
		product.EnvAuthToken: "local-token",
		"UPSTREAM_TOKEN":     "upstream-token",
	})
	err := Run([]string{
		"serve", "status", "--status-surface", "page",
		"--status-api-url", "http://status.example/api/status",
		"--status-api-token-env", "UPSTREAM_TOKEN", "-w", "workspace",
	}, strings.NewReader(""), &bytes.Buffer{}, lookup)
	if err == nil || !strings.Contains(err.Error(), "--status-api-token-env requires an https --status-api-url") {
		t.Fatalf("Run error = %v, want HTTPS requirement", err)
	}

	lookup = testEnv(map[string]string{"UPSTREAM_TOKEN": "upstream-token"})
	err = Run([]string{
		"serve", "status", "--status-surface", "page",
		"--status-api-url", "https://status.example/api/status",
		"--status-api-token-env", "UPSTREAM_TOKEN", "-w", "workspace",
	}, strings.NewReader(""), &bytes.Buffer{}, lookup)
	if err == nil || !strings.Contains(err.Error(), product.EnvAuthToken+" must be set") {
		t.Fatalf("Run error = %v, want local proxy authentication requirement", err)
	}
}

func TestServeStatusAPIOnlyStartsWithoutDashboard(t *testing.T) {
	workspace := t.TempDir()
	var output bytes.Buffer
	err := Run([]string{"serve", "status", "--status-surface", "api", "--workspace", workspace, "--addr", "invalid-address"}, strings.NewReader(""), &output, nil)
	if err == nil || !strings.Contains(err.Error(), "missing port in address") {
		t.Fatalf("Run error = %v, want listener address error", err)
	}
	if !strings.Contains(output.String(), "[status] "+product.DisplayName+" status API: http://invalid-address/api/status") {
		t.Fatalf("serve status API-only output = %q", output.String())
	}
}

func TestServeWebhookUsesWorkspaceResolution(t *testing.T) {
	err := Run([]string{"serve", "webhook"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("Run error = %v, want required-workspace error", err)
	}
}

func TestServePollUsesWorkspaceResolutionAndValidatesInterval(t *testing.T) {
	err := Run([]string{"serve", "poll"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("Run error = %v, want required-workspace error", err)
	}
	err = Run([]string{"serve", "poll", "--workspace", "workspace", "--poll-interval", "0s"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "positive Go duration") {
		t.Fatalf("Run error = %v, want invalid polling-interval error", err)
	}
}

func TestServeWorkerUsesWorkspaceResolutionAndValidatesConcurrency(t *testing.T) {
	err := Run([]string{"serve", "worker"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("Run error = %v, want required-workspace error", err)
	}
	err = Run([]string{"serve", "worker", "--workspace", "workspace", "--worker-concurrency", "0"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "positive integer") {
		t.Fatalf("Run error = %v, want invalid worker-concurrency error", err)
	}
}

func TestStartupUsesWorkspaceEnvironmentWhenArgumentIsOmitted(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := filepath.Join(root, "control")
	remote := filepath.Join(root, "control-remote.git")
	if output, err := exec.Command("git", "init", "--bare", "--quiet", remote).CombinedOutput(); err != nil {
		t.Fatalf("initialize test control-repo remote: %v: %s", err, output)
	}
	if output, err := exec.Command("git", "clone", "--quiet", remote, controlRepo).CombinedOutput(); err != nil {
		t.Fatalf("clone test control repo: %v: %s", err, output)
	}
	lookup := testEnv(map[string]string{
		product.EnvWorkspace:   workspace,
		product.EnvControlRepo: controlRepo,
	})
	var output bytes.Buffer
	if err := Run(nil, strings.NewReader(""), &output, lookup); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, localdata.DatabaseFile)); err != nil {
		t.Fatalf("workspace from environment was not initialized: %v", err)
	}
	if !strings.Contains(output.String(), workspace) {
		t.Fatalf("startup output %q does not report environment workspace %q", output.String(), workspace)
	}
	if strings.Contains(output.String(), "Control repo remote URL:") {
		t.Fatalf("existing Git checkout unexpectedly prompted for a remote: %q", output.String())
	}
}

func TestStartupInitializesWorkspaceWhenUnconfigured(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := filepath.Join(root, "control")
	remote := filepath.Join(root, "control-remote.git")
	if output, err := exec.Command("git", "init", "--bare", "--quiet", remote).CombinedOutput(); err != nil {
		t.Fatalf("initialize test control-repo remote: %v: %s", err, output)
	}
	var output bytes.Buffer
	setupInput := strings.NewReader(controlRepo + "\n" + remote + "\n")
	if err := Run([]string{"-w", workspace}, setupInput, &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(workspace, "config.yaml"),
		filepath.Join(workspace, localdata.DatabaseFile),
		filepath.Join(workspace, "artifacts"),
		filepath.Join(controlRepo, ".git"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected startup to create %q: %v", path, err)
		}
	}
	if !strings.Contains(output.String(), "Local workspace ready.") {
		t.Fatalf("startup output = %q, want workspace-ready confirmation", output.String())
	}
	if !strings.Contains(output.String(), "Control repo remote URL:") {
		t.Fatalf("startup output = %q, want remote-repository prompt", output.String())
	}
	gotRemote, err := exec.Command("git", "-C", controlRepo, "remote", "get-url", "origin").Output()
	if err != nil || strings.TrimSpace(string(gotRemote)) != remote {
		t.Fatalf("control repo origin = %q, error = %v; want %q", gotRemote, err, remote)
	}
	output.Reset()
	if err := Run([]string{"-w", workspace}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatalf("second startup should use saved workspace config: %v", err)
	}
	if strings.Contains(output.String(), "Control repo path") {
		t.Fatalf("second startup unexpectedly prompted for setup: %q", output.String())
	}
}

func TestStartupRequiresRemoteForNonGitControlRepo(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := filepath.Join(root, "control")
	err := Run([]string{"--control-repo", controlRepo, "-w", workspace}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "control repo remote is required") {
		t.Fatalf("Run error = %v, want required-remote error", err)
	}
	if _, statErr := os.Stat(controlRepo); !os.IsNotExist(statErr) {
		t.Fatalf("control repo location was unexpectedly created: %v", statErr)
	}
}

func TestServePromptsForRemoteWhenConfiguredControlRepoIsMissing(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := filepath.Join(root, "control")
	var output bytes.Buffer
	err := Run([]string{"serve", "ui", "-w", workspace}, strings.NewReader(""), &output, testEnv(map[string]string{
		product.EnvControlRepo: controlRepo,
	}))
	if err == nil || !strings.Contains(err.Error(), "control repo remote is required") {
		t.Fatalf("Run error = %v, want required-remote error", err)
	}
	if !strings.Contains(output.String(), "Control repo remote URL:") {
		t.Fatalf("serve output = %q, want remote-repository prompt", output.String())
	}
	if strings.Contains(output.String(), product.DisplayName+" local web UI:") {
		t.Fatalf("serve started before control-repo setup completed: %q", output.String())
	}
}

func TestStartupRequiresWorkspace(t *testing.T) {
	err := Run(nil, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("Run error = %v, want required-workspace error", err)
	}
}

func TestInitSubcommandIsNotAvailable(t *testing.T) {
	err := Run([]string{"init"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "setup runs automatically") {
		t.Fatalf("Run error = %v, want automatic-setup guidance", err)
	}
}

func TestRunsCommandExposesPersistedRunAndStageOutcomes(t *testing.T) {
	workspace := t.TempDir()
	store, _, err := openStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.SaveRun(context.Background(), build.Run{
		ID: "run-1", Repository: "github:42", Commit: strings.Repeat("a", 40),
		Status: "succeeded", Trigger: "manual", StartedAt: now, FinishedAt: now,
		Version: "1.4.12.7", ReusedRun: "run-0",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRun(context.Background(), build.Run{
		ID: "run-f", Repository: "github:42", Commit: strings.Repeat("b", 40),
		Status: "failed", Trigger: "manual", StartedAt: now.Add(-time.Hour), FinishedAt: now.Add(-time.Hour),
		Failure:       &build.Failure{Kind: build.FailureBuild, Stage: "test", Step: 2, Command: "npm test", ExitStatus: 1},
		PassedOnRetry: "run-p",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStage(context.Background(), build.StageRun{
		RunID: "run-1", Name: "build", Status: "succeeded", StartedAt: now,
		FinishedAt: now, OutputHash: "digest",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := Run([]string{"-w", workspace, "runs"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"run-1", "succeeded", "build", "digest", "version: 1.4.12.7", "reused: run run-0",
		"failure: build failure in stage test, step 2 (npm test), exit status 1", "passed on retry: run run-p"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("runs output %q does not include %q", output.String(), expected)
		}
	}
}

func TestRunsHelpPrintsCleanupCommandsWithoutWorkspace(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"runs", "--help"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		product.Name + " -w <workspace> runs [run-id]",
		product.Name + " -w <workspace> runs delete <run-id>",
		product.Name + " -w <workspace> runs clear [--yes]",
		"prompts for confirmation",
		"Active runs are preserved",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("runs help output %q does not include %q", output.String(), expected)
		}
	}
}

func TestRunsDeleteRemovesCompletedRunAndArtifacts(t *testing.T) {
	workspace := t.TempDir()
	store, _, err := openStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	const runID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	now := time.Now().UTC()
	if err := store.SaveRun(context.Background(), build.Run{
		ID: runID, Repository: "repo", Commit: strings.Repeat("a", 40),
		Status: "succeeded", Trigger: "manual", StartedAt: now, FinishedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStage(context.Background(), build.StageRun{
		RunID: runID, Name: "build", Status: "succeeded", StartedAt: now, FinishedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(workspace, "artifacts", runID, "artifacts", "release", "app.bin")
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifactPath, []byte("build output"), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := Run([]string{"-w", workspace, "runs", "delete", runID}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Deleted run "+runID) {
		t.Fatalf("delete output = %q", output.String())
	}
	store, _, err = openStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runs, err := store.Runs(context.Background(), "")
	if err != nil || len(runs) != 0 {
		t.Fatalf("runs after delete = %#v, err=%v; want none", runs, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "artifacts", runID)); !os.IsNotExist(err) {
		t.Fatalf("run artifacts remain after delete (stat error %v)", err)
	}
}

func TestRunsClearConfirmsAndPreservesActiveBuilds(t *testing.T) {
	workspace := t.TempDir()
	store, _, err := openStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	const completedID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const activeID = "cccccccccccccccccccccccccccccccc"
	now := time.Now().UTC()
	for _, run := range []build.Run{
		{ID: completedID, Repository: "repo", Commit: "done", Status: "succeeded", Trigger: "manual", StartedAt: now, FinishedAt: now},
		{ID: activeID, Repository: "repo", Commit: "active", Status: "running", Trigger: "manual", StartedAt: now},
	} {
		if err := store.SaveRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(workspace, "artifacts", completedID, "artifacts", "package", "app.bin")
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifactPath, []byte("build output"), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := Run([]string{"-w", workspace, "runs", "clear"}, strings.NewReader("no\n"), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Cleanup cancelled.") {
		t.Fatalf("declined cleanup output = %q", output.String())
	}
	if _, err := os.Stat(artifactPath); err != nil {
		t.Fatalf("declining cleanup removed artifacts: %v", err)
	}

	output.Reset()
	if err := Run([]string{"-w", workspace, "runs", "clear", "--yes"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Deleted 1 completed build") {
		t.Fatalf("confirmed cleanup output = %q", output.String())
	}
	store, _, err = openStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runs, err := store.Runs(context.Background(), "")
	if err != nil || len(runs) != 1 || runs[0].ID != activeID {
		t.Fatalf("runs after cleanup = %#v, err=%v; want only active run", runs, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "artifacts", completedID)); !os.IsNotExist(err) {
		t.Fatalf("confirmed cleanup left artifacts (stat error %v)", err)
	}
}

func TestRepoListUsesWorkspaceEnvironment(t *testing.T) {
	workspace := t.TempDir()
	var output bytes.Buffer
	if err := Run([]string{"repo", "list"}, strings.NewReader(""), &output, testEnv(map[string]string{
		product.EnvWorkspace: workspace,
	})); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "No Git repositories registered.") {
		t.Fatalf("repo list output = %q", output.String())
	}
}

func TestRepoAddRegistersRepositoryInControlRepo(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := initializeControlRepo(t, root)
	remoteRepo := filepath.Join(root, "target.git")
	if output, err := exec.Command("git", "init", "--bare", "--quiet", remoteRepo).CombinedOutput(); err != nil {
		t.Fatalf("initialize target repo: %v: %s", err, output)
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("control_repo: "+controlRepo+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := Run([]string{"-w", workspace, "repo", "add", remoteRepo}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatalf("repo add: %v", err)
	}
	registry, err := os.ReadFile(filepath.Join(controlRepo, controlrepo.RegistryPath))
	if err != nil {
		t.Fatalf("read control-repo registry: %v", err)
	}
	if !strings.Contains(string(registry), remoteRepo) {
		t.Fatalf("control-repo registry %q does not contain target URL %q", registry, remoteRepo)
	}
	if !strings.Contains(output.String(), "Control repo updated and pushed") ||
		!strings.Contains(output.String(), controlrepo.RegistryPath) {
		t.Fatalf("repo add output %q does not report registry path", output.String())
	}
}

func TestStartupSyncsExternalControlRepoAndRegistersItsTargets(t *testing.T) {
	root := t.TempDir()
	controlRepo := initializeControlRepo(t, root)
	controlRemote := filepath.Join(root, "control-remote.git")
	targetRemote := initializeTargetRepo(t, root)
	externalControl := filepath.Join(root, "external-control")
	if output, err := exec.Command("git", "clone", "--quiet", controlRemote, externalControl).CombinedOutput(); err != nil {
		t.Fatalf("clone external control repo: %v: %s", err, output)
	}
	for _, args := range [][]string{
		{"-C", externalControl, "config", "user.name", "External Editor"},
		{"-C", externalControl, "config", "user.email", "external@example.com"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	// The second cannot be reached, which must not stop anything.
	registry := "repositories:\n  - url: " + targetRemote + "\n  - url: " + filepath.Join(root, "missing.git") + "\n"
	if err := os.WriteFile(filepath.Join(externalControl, controlrepo.RegistryPath), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", externalControl, "add", controlrepo.RegistryPath},
		{"-C", externalControl, "commit", "-m", "Register target repository"},
		{"-C", externalControl, "push"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}

	workspace := filepath.Join(root, "workspace")
	var output bytes.Buffer
	if err := Run([]string{"-w", workspace}, strings.NewReader(""), &output, testEnv(map[string]string{
		product.EnvControlRepo: controlRepo,
	})); err != nil {
		t.Fatalf("startup after external control-repo update: %v", err)
	}

	output.Reset()
	if err := Run([]string{"-w", workspace, "repo", "list"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatalf("repo list: %v", err)
	}
	if !strings.Contains(output.String(), targetRemote) || !strings.Contains(output.String(), "missing.git") {
		t.Fatalf("repository cache after startup sync = %q, want both targets", output.String())
	}
}

func initializeControlRepo(t *testing.T, root string) string {
	t.Helper()
	controlRepo := filepath.Join(root, "control")
	remote := filepath.Join(root, "control-remote.git")
	for _, args := range [][]string{
		{"init", "--bare", "--quiet", remote},
		{"clone", "--quiet", remote, controlRepo},
		{"-C", controlRepo, "config", "user.name", "Test User"},
		{"-C", controlRepo, "config", "user.email", "test@example.com"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(controlRepo, "README.md"), []byte("control repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", controlRepo, "add", "README.md"},
		{"-C", controlRepo, "commit", "-m", "Initial control repo"},
		{"-C", controlRepo, "push", "--set-upstream", "origin", "HEAD"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	return controlRepo
}

func initializeTargetRepo(t *testing.T, root string) string {
	t.Helper()
	remote := filepath.Join(root, "target-remote.git")
	working := filepath.Join(root, "target-working")
	for _, args := range [][]string{
		{"init", "--bare", "--quiet", remote},
		{"clone", "--quiet", remote, working},
		{"-C", working, "config", "user.name", "Target Editor"},
		{"-C", working, "config", "user.email", "target@example.com"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(working, "README.md"), []byte("target repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", working, "add", "README.md"},
		{"-C", working, "commit", "-m", "Initial target repo"},
		{"-C", working, "push", "--set-upstream", "origin", "HEAD"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	return remote
}

func TestRunCommandUsesWorkspaceEnvironment(t *testing.T) {
	workspace := t.TempDir()
	err := Run([]string{"run", "https://github.com/acme/tool.git", strings.Repeat("a", 40)},
		strings.NewReader(""), &bytes.Buffer{}, testEnv(map[string]string{product.EnvWorkspace: workspace, product.EnvControlRepo: emptyControlRepo(t)}))
	if err == nil || !strings.Contains(err.Error(), "find repository") {
		t.Fatalf("Run error = %v, want repository lookup error after opening environment workspace", err)
	}
}

func TestExplicitWorkspaceTakesPrecedenceOverEnvironment(t *testing.T) {
	workspace, err := resolveWorkspace("explicit-workspace", testEnv(map[string]string{
		product.EnvWorkspace: "environment-workspace",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if workspace != "explicit-workspace" {
		t.Fatalf("workspace = %q, want explicit argument", workspace)
	}
}

func TestQueueLimitUsesHigherDefaultAndConfiguredValue(t *testing.T) {
	if got := queueLimit(config.Config{}); got != 1000 {
		t.Fatalf("default queue limit = %d, want 1000", got)
	}
	if got := queueLimit(config.Config{QueueSize: 2500}); got != 2500 {
		t.Fatalf("configured queue limit = %d, want 2500", got)
	}
}

func emptyControlRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if output, err := exec.Command("git", "init", "--quiet", dir).CombinedOutput(); err != nil {
		t.Fatalf("initialize test control repo: %v: %s", err, output)
	}
	return dir
}

func TestBuildingCommandsRefuseToStartWithoutAControlRepo(t *testing.T) {
	for _, args := range [][]string{
		{"run", "https://github.com/acme/tool.git", strings.Repeat("a", 40)},
		{"serve", "worker"},
	} {
		err := Run(args, strings.NewReader(""), &bytes.Buffer{},
			testEnv(map[string]string{product.EnvWorkspace: t.TempDir()}))
		if err == nil || !strings.Contains(err.Error(), product.EnvControlRepo) {
			t.Errorf("Run(%v) error = %v, want a missing control repo error", args, err)
		}
	}
}

func testEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestRunCommandResolvesBranchToFullCommit(t *testing.T) {
	remote := initializeTargetRepo(t, t.TempDir())
	want, err := exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "refs/heads/master").CombinedOutput()
	branch := "master"
	if err != nil {
		branch = "main"
		want, err = exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "refs/heads/main").CombinedOutput()
		if err != nil {
			t.Fatalf("find pushed branch: %v: %s", err, want)
		}
	}
	commit := strings.TrimSpace(string(want))

	var output bytes.Buffer
	_ = Run([]string{"run", remote, branch}, strings.NewReader(""), &output,
		testEnv(map[string]string{product.EnvWorkspace: t.TempDir(), product.EnvControlRepo: emptyControlRepo(t)}))
	if !strings.Contains(output.String(), "Resolved "+branch+" to "+commit) {
		t.Fatalf("output = %q, want the branch resolved to %s", output.String(), commit)
	}
}

func TestRunCommandReportsUnknownRef(t *testing.T) {
	remote := initializeTargetRepo(t, t.TempDir())
	err := Run([]string{"run", remote, "no-such-branch"}, strings.NewReader(""), &bytes.Buffer{},
		testEnv(map[string]string{product.EnvWorkspace: t.TempDir(), product.EnvControlRepo: emptyControlRepo(t)}))
	if err == nil || !strings.Contains(err.Error(), "no-such-branch") {
		t.Fatalf("Run error = %v, want an unknown-ref error", err)
	}
}

func TestIsFullCommitSHA(t *testing.T) {
	for value, want := range map[string]bool{
		strings.Repeat("a", 40): true,
		strings.Repeat("F", 64): true,
		strings.Repeat("a", 39): false,
		"main":                  false,
		strings.Repeat("g", 40): false,
	} {
		if got := isFullCommitSHA(value); got != want {
			t.Errorf("isFullCommitSHA(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestExtractWorkspaceAcceptsEveryFormAnywhere(t *testing.T) {
	for _, args := range [][]string{
		{"-w", "ws", "runs"}, {"runs", "-w", "ws"}, {"--workspace", "ws", "runs"},
		{"-w=ws", "runs"}, {"runs", "--workspace=ws"},
	} {
		rest, workspace, err := extractWorkspace(args)
		if err != nil || workspace != "ws" || len(rest) != 1 || rest[0] != "runs" {
			t.Errorf("extractWorkspace(%v) = %v, %q, %v", args, rest, workspace, err)
		}
	}
}

func TestExtractWorkspaceRejectsMissingEmptyAndDuplicate(t *testing.T) {
	for _, args := range [][]string{{"runs", "-w"}, {"-w", ""}, {"-w=", "runs"}, {"-w", "a", "--workspace", "b"}} {
		if _, _, err := extractWorkspace(args); err == nil {
			t.Errorf("extractWorkspace(%v) succeeded, want an error", args)
		}
	}
}

func TestPositionalWorkspaceIsRejected(t *testing.T) {
	workspace := t.TempDir()
	for _, args := range [][]string{{workspace}, {"setup", "docker", workspace}, {"status", "agent", workspace}, {"serve", "ui", workspace}} {
		if err := Run(args, strings.NewReader(""), &bytes.Buffer{}, nil); err == nil {
			t.Errorf("Run(%v) succeeded, want an error for a positional workspace", args)
		}
	}
}

func TestSetupListsTopicsAndRejectsUnknown(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"setup"}, strings.NewReader(""), &output, nil); err != nil || !strings.Contains(output.String(), "docker") {
		t.Fatalf("setup output = %q, err = %v", output.String(), err)
	}
	if err := Run([]string{"setup", "nope"}, strings.NewReader(""), &bytes.Buffer{}, nil); err == nil {
		t.Fatal("expected an error for an unknown setup topic")
	}
}

func TestStatusListsCategoriesAndRejectsUnknown(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"status", "--help"}, strings.NewReader(""), &output, nil); err != nil ||
		!strings.Contains(output.String(), "agent-builder") || !strings.Contains(output.String(), "read") {
		t.Fatalf("status --help = %q, err = %v", output.String(), err)
	}
	err := Run([]string{"status", "nope"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "agent-builder") {
		t.Fatalf("err = %v, want an unknown-category error that lists the categories", err)
	}
	output.Reset()
	if err := Run([]string{"status", "agent", "--help"}, strings.NewReader(""), &output, nil); err != nil || !strings.Contains(output.String(), "It is read-only") {
		t.Fatalf("status agent --help = %q, err = %v", output.String(), err)
	}
	output.Reset()
	if err := Run([]string{"status", "agent-builder"}, strings.NewReader(""), &output, nil); err != nil ||
		!strings.Contains(output.String(), "local Docker engine") {
		t.Fatalf("status agent-builder = %q, err = %v", output.String(), err)
	}
	if err := Run([]string{"status", "docker"}, strings.NewReader(""), &bytes.Buffer{}, nil); err == nil {
		t.Fatal("docker is a backend shown under agent, not a status category")
	}
	if err := Run([]string{"doctor", "docker"}, strings.NewReader(""), &bytes.Buffer{}, nil); err == nil {
		t.Fatal("the old doctor command should be gone, not an alias")
	}
}

func TestStatusWithNoCategoryReportsEveryCategoryAndFailsIfAnyIsNotReady(t *testing.T) {
	var ran []string
	original := statusCategories
	t.Cleanup(func() { statusCategories = original })
	statusCategories = func() []statusCategory {
		report := func(name string, err error) statusCategory {
			return statusCategory{name: name, summary: name, run: func(args []string, _ string, out io.Writer, _ config.LookupEnv) error {
				ran = append(ran, name+":"+strings.Join(args, ","))
				fmt.Fprintln(out, name+" report")
				return err
			}}
		}
		return []statusCategory{report("first", nil), report("second", errors.New("second is not ready")), report("third", nil)}
	}

	var output bytes.Buffer
	err := Run([]string{"status"}, strings.NewReader(""), &output, nil)
	if err == nil || !strings.Contains(err.Error(), "second is not ready") {
		t.Fatalf("err = %v, want the failing category's error", err)
	}
	if strings.Join(ran, " ") != "first: second: third:" {
		t.Fatalf("categories run = %v; one failure must not stop the others from reporting", ran)
	}
	for _, want := range []string{"=== first ===", "first report", "=== second ===", "=== third ===", "third report"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output does not contain %q:\n%s", want, output.String())
		}
	}

	// Naming a category runs only that one, and hands it the flags.
	ran, output = nil, bytes.Buffer{}
	if err := Run([]string{"status", "third", "--port", "2376"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ran, " ") != "third:--port,2376" || strings.Contains(output.String(), "===") {
		t.Fatalf("categories run = %v, output = %q; want only third, with its flags and no headers", ran, output.String())
	}
}

func TestExecutionBackendFollowsTheConfiguredBackend(t *testing.T) {
	if _, ok := newExecutionBackend(config.Config{}, nil, nil, nil).(*execution.DockerCLI); !ok {
		t.Error("the default backend is not the local Docker engine")
	}
	cluster, ok := newExecutionBackend(config.Config{
		ExecutionBackend: config.ExecutionKubernetes,
		Kubernetes:       config.KubernetesConfig{Context: "minikube", Namespace: "builds"},
	}, nil, nil, nil).(*execution.Cluster)
	if !ok || cluster.Pods.Context != "minikube" || cluster.Pods.Namespace != "builds" || cluster.Images == nil {
		t.Fatalf("kubernetes backend = %+v, want pods in the configured context and namespace with Docker building images", cluster)
	}
}

func TestRunCommandChecksTheRebuildReasonFirst(t *testing.T) {
	commit := strings.Repeat("a", 40)
	for args, want := range map[string][]string{
		"blank reason":   {"run", "https://github.com/acme/tool.git", commit, "--rebuild", "  "},
		"missing reason": {"run", "https://github.com/acme/tool.git", commit, "--rebuild"},
		"equals form":    {"run", "https://github.com/acme/tool.git", commit, "--rebuild="},
	} {
		err := Run(want, strings.NewReader(""), &bytes.Buffer{},
			testEnv(map[string]string{product.EnvWorkspace: t.TempDir()}))
		if err == nil || strings.Contains(err.Error(), product.EnvControlRepo) {
			t.Errorf("%s: error = %v, want the reason refused before anything else", args, err)
		}
	}
	// A valid reason gets as far as the missing control repo.
	err := Run([]string{"run", "--rebuild", "base image patched", "https://github.com/acme/tool.git", commit},
		strings.NewReader(""), &bytes.Buffer{}, testEnv(map[string]string{product.EnvWorkspace: t.TempDir()}))
	if err == nil || !strings.Contains(err.Error(), product.EnvControlRepo) {
		t.Fatalf("error = %v, want the missing control repo", err)
	}
}

func TestRunInlineStopsWhenTheCommitIsAlreadyBuilding(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := build.Repository{ID: "github:1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
	if err := store.SaveRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	if _, err := store.StartInlineBuild(ctx, build.TriggerRequest{RepositoryURL: repo.URL, Commit: commit, Trigger: "manual"},
		"inline:other:1", time.Minute); err != nil {
		t.Fatal(err)
	}
	// The same repository spelled without ".git" still finds the slot.
	_, err = runInline(ctx, &build.Service{Store: store}, store,
		build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool", Commit: commit, Trigger: "manual"})
	if !errors.Is(err, localdata.ErrBuildActive) || !strings.Contains(err.Error(), "Nothing was started") {
		t.Fatalf("error = %v, want the build refused because another is running", err)
	}
	if runs, err := store.Runs(ctx, ""); err != nil || len(runs) != 0 {
		t.Fatalf("runs = %v, %v; want none recorded", runs, err)
	}
}

func TestRunInlineGivesTheSlotBackWhenItFinishes(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := build.Repository{ID: "github:1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
	if err := store.SaveRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	request := build.TriggerRequest{RepositoryURL: repo.URL, Commit: strings.Repeat("a", 40), Trigger: "manual"}
	// The service has no engine, so the build fails at once.
	if _, err := runInline(ctx, &build.Service{Store: store}, store, request); err == nil || errors.Is(err, localdata.ErrBuildActive) {
		t.Fatalf("error = %v, want the build's own failure", err)
	}
	if _, found, err := store.ActiveBuild(ctx, repo.URL, request.Commit); err != nil || found {
		t.Fatalf("slot still held (%v, %v) after the build finished", found, err)
	}
}

func TestFailureAdviceDependsOnTheKind(t *testing.T) {
	commit := strings.Repeat("a", 40)
	advice := func(kind string) string {
		var out bytes.Buffer
		printFailureAdvice(&out, "ws", "https://github.com/acme/tool.git", build.Run{Commit: commit,
			Failure: &build.Failure{Kind: kind, Stage: "test", Step: 1, Command: "npm test", ExitStatus: 1}})
		return out.String()
	}
	if got := advice(build.FailureBuild); !strings.Contains(got, "--rebuild") || !strings.Contains(got, commit) ||
		!strings.Contains(got, "will not rerun them") {
		t.Errorf("build failure advice = %q", got)
	}
	for _, kind := range []string{build.FailureInfrastructure, build.FailureKilled} {
		if got := advice(kind); strings.Contains(got, "--rebuild") || !strings.Contains(got, "may pass") {
			t.Errorf("%s advice = %q", kind, got)
		}
	}
	if got := advice(build.FailureInterrupted); !strings.Contains(got, "to continue") || strings.Contains(strings.ToLower(got), "fail") {
		t.Errorf("interrupted advice = %q", got)
	}
}

func TestVersionPrintsTheBuild(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"--version"}, {"-w", t.TempDir(), "--version"}} {
		var output bytes.Buffer
		if err := Run(args, strings.NewReader(""), &output, func(string) (string, bool) { return "", false }); err != nil {
			t.Fatalf("Run(%q): %v", args, err)
		}
		if want := product.Name + " " + product.BuildDescription() + "\n"; output.String() != want {
			t.Fatalf("Run(%q) printed %q, want %q", args, output.String(), want)
		}
	}
}

func TestHowOftenRepositoriesAreChecked(t *testing.T) {
	for _, test := range []struct {
		args string
		want time.Duration
	}{
		{"", time.Hour},
		{"webhook", time.Hour},
		{"poll webhook", time.Hour},
		{"poll", 5 * time.Minute},
		{"poll webhook --poll-interval 2m", 2 * time.Minute},
		{"webhook --poll-interval 0", 0},
		{"ui worker", 0},
	} {
		options, err := parseServeOptions(strings.Fields(test.args))
		if err != nil {
			t.Errorf("%q: %v", test.args, err)
		} else if got := options.checkInterval(); got != test.want {
			t.Errorf("%q checks every %s, want %s", test.args, got, test.want)
		}
	}
	// Without a webhook secret, the default components depend on the checks.
	options, err := parseServeOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := configureServeWebhook(options, func() (string, error) { return "", errors.New("no secret") }); err != nil {
		t.Fatal(err)
	}
	if got := options.checkInterval(); got != 5*time.Minute {
		t.Errorf("without webhooks, repositories are checked every %s", got)
	}
}
