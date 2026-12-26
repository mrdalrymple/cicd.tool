package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/config"
	"app/internal/web"
)

func TestControlRepoSetupNeedsTheCodeAndSavesTheURLOnce(t *testing.T) {
	workspace := t.TempDir()
	var output bytes.Buffer
	setup, err := newControlRepoSetup(workspace, "", &output)
	if err != nil {
		t.Fatal(err)
	}
	var cloned []string
	setup.checkout = func(_ context.Context, path, url string) (string, error) {
		cloned = append(cloned, path+" "+url)
		if strings.Contains(url, "missing") {
			return "", errors.New("clone control repo: repository not found")
		}
		return "", nil
	}
	code := setup.code
	const url = "https://example.com/owner/control.git"

	if err := setup.Submit(context.Background(), url, "wrong"); !errors.Is(err, web.ErrSetupCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if err := setup.Submit(context.Background(), filepath.Join(workspace, "local"), code); err == nil {
		t.Fatal("a local path was accepted")
	}
	if err := setup.Submit(context.Background(), "https://example.com/missing.git", code); err == nil {
		t.Fatal("a failed clone was accepted")
	}
	if cfg, _ := config.Load(workspace, "", nil); cfg.ControlRepoURL != "" {
		t.Fatalf("a failed setup saved %q", cfg.ControlRepoURL)
	}
	select {
	case <-setup.Done():
		t.Fatal("setup finished before a submit succeeded")
	default:
	}

	if err := setup.Submit(context.Background(), url, code); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(workspace, config.ControlRepoDir) + " " + url; cloned[len(cloned)-1] != want {
		t.Fatalf("cloned %q, want %q", cloned[len(cloned)-1], want)
	}
	cfg, err := config.Load(workspace, "", nil)
	if err != nil || cfg.ControlRepoURL != url {
		t.Fatalf("saved URL = %q, %v", cfg.ControlRepoURL, err)
	}
	select {
	case <-setup.Done():
	default:
		t.Fatal("setup did not finish")
	}
	if err := setup.Submit(context.Background(), url, code); err == nil {
		t.Fatal("a second setup was accepted")
	}
}

func TestControlRepoSetupAcceptsTheAuthToken(t *testing.T) {
	setup, err := newControlRepoSetup(t.TempDir(), "token-value", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	setup.checkout = func(context.Context, string, string) (string, error) { return "", nil }
	if err := setup.Submit(context.Background(), "https://example.com/c.git", "token-value"); err != nil {
		t.Fatal(err)
	}
}

func TestServeWithoutAControlRepoNeedsTheUIToSetOneUp(t *testing.T) {
	err := Run([]string{"serve", "worker", "-w", t.TempDir()}, strings.NewReader(""), &bytes.Buffer{}, testEnv(nil))
	if err == nil || !strings.Contains(err.Error(), "control repo is not configured") {
		t.Fatalf("Run error = %v", err)
	}
}

func TestBrowseAddressNamesAnyInterface(t *testing.T) {
	if got := browseAddress("127.0.0.1:8080"); got != "http://127.0.0.1:8080/" {
		t.Fatalf("loopback: %q", got)
	}
	if got := browseAddress("0.0.0.0:8080"); !strings.HasPrefix(got, "http://<this host>:8080/") {
		t.Fatalf("all interfaces: %q", got)
	}
}
