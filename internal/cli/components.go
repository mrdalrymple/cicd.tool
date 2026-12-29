package cli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/execution"
	"app/internal/sourcelink"
)

// componentCheckTimeout bounds one check, so that something that hangs does not
// make the others look out of date.
const componentCheckTimeout = 20 * time.Second

type componentStore interface {
	SaveComponentHealth(context.Context, build.ComponentHealth) error
	RemoveComponentHealth(context.Context, string) error
}

// componentCheck is one part of the installation that a worker uses. A nil
// check is for a part whose state is fixed.
type componentCheck struct {
	health build.ComponentHealth
	check  func(context.Context) error
}

// workerComponents are the checks of what this worker's builds run on. None of
// them starts or changes anything.
func workerComponents(cfg config.Config) []componentCheck {
	docker := newDockerCLI(cfg)
	kubernetes := cfg.ExecutionBackend == config.ExecutionKubernetes
	var checks []componentCheck
	if kubernetes {
		pods := &execution.Kubernetes{Context: cfg.Kubernetes.Context, Namespace: cfg.Kubernetes.Namespace}
		checks = append(checks, componentCheck{
			health: build.ComponentHealth{Name: build.ComponentAgents, Label: "Build agents",
				Summary: fmt.Sprintf("Kubernetes runs each stage in a pod (context %s, namespace %s)", cfg.Kubernetes.Context, cfg.Kubernetes.Namespace)},
			check: pods.ForPlatform("").CheckBuildReadiness,
		})
	}
	for _, target := range []struct{ name, os, label string }{
		{build.ComponentImagesLinux, "linux", "Linux"},
		{build.ComponentImagesWindows, "windows", "Windows"},
	} {
		health := build.ComponentHealth{Name: target.name, Label: "Build agents, " + target.label,
			Summary: "Docker on the server runs the stages and builds their images"}
		if kubernetes {
			health.Label = "Image builder, " + target.label
			health.Summary = "Docker on the server builds the images that stages run in"
		}
		if !docker.Supports(target.os) {
			health.State = build.ComponentUnavailable
			health.Summary = "This server cannot run " + target.label + " containers, so builds with a " + target.label + " stage are blocked"
			checks = append(checks, componentCheck{health: health})
			continue
		}
		if target.os == "windows" && strings.TrimSpace(cfg.Docker.Contexts["windows"]) == "" {
			// Most installations have no Windows engine and miss nothing.
			health.State = build.ComponentUnavailable
		}
		checks = append(checks, componentCheck{health: health,
			check: func(ctx context.Context) error { return docker.EngineRunning(ctx, target.os+"/amd64") }})
	}
	return checks
}

// run checks once. A state set beforehand is what a failed check means.
func (c componentCheck) run(ctx context.Context, reporter string) build.ComponentHealth {
	result := c.health
	result.Reporter, result.StaleAfter = reporter, build.ComponentStaleAfter
	if c.check != nil {
		probe, cancel := context.WithTimeout(ctx, componentCheckTimeout)
		defer cancel()
		if err := c.check(probe); err == nil {
			result.State = build.ComponentOnline
		} else {
			if result.State == "" {
				result.State = build.ComponentOffline
			}
			result.Detail = withoutURLCredentials(err.Error())
		}
	}
	result.CheckedAt = time.Now()
	return result
}

// reportComponents keeps the health of what this worker uses up to date.
func reportComponents(ctx context.Context, store componentStore, reporter string, checks []componentCheck, every time.Duration, out io.Writer) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	logged := ""
	for {
		problem := ""
		for _, check := range checks {
			result := check.run(ctx, reporter)
			if ctx.Err() != nil {
				break
			}
			if err := store.SaveComponentHealth(ctx, result); err != nil && ctx.Err() == nil {
				problem = err.Error()
			}
		}
		if problem != "" && problem != logged {
			fmt.Fprintf(out, "[worker] Could not save component health: %s\n", problem)
		}
		logged = problem
		select {
		case <-ctx.Done():
			// The next container has another name, so nothing would replace these.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := store.RemoveComponentHealth(cleanup, reporter); err != nil {
				fmt.Fprintf(out, "[worker] %v\n", err)
			}
			return
		case <-ticker.C:
		}
	}
}

type syncedRepository interface {
	RemoteURL(context.Context) (string, error)
	Head(context.Context) (string, error)
	CommitURL(repositoryURL, sha string) (string, error)
}

// controlRepoReporter records each sync of the control repo: the sync fetches,
// so it is also the check that the remote can be reached.
func controlRepoReporter(store componentStore, repository syncedRepository, staleAfter func() time.Duration, out io.Writer) func(context.Context, error) {
	return func(ctx context.Context, syncErr error) {
		if ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		health := build.ComponentHealth{Name: build.ComponentControlRepo, Label: "Control repository",
			State: build.ComponentOnline, CheckedAt: time.Now(), StaleAfter: staleAfter()}
		if syncErr != nil {
			health.State = build.ComponentOffline
			health.Detail = "The last sync failed, so the version shown here stays in use: " + withoutURLCredentials(syncErr.Error())
		}
		if remote, err := repository.RemoteURL(ctx); err == nil {
			health.Summary, health.URL = sourcelink.Repository(remote)
			// An empty repository has no commit yet.
			if head, err := repository.Head(ctx); err == nil {
				health.Version = head
				if link, err := repository.CommitURL(remote, head); err == nil {
					health.VersionURL = link
				}
			}
		}
		if err := store.SaveComponentHealth(ctx, health); err != nil {
			fmt.Fprintf(out, "[status] %v\n", err)
		}
	}
}

// controlRepoStaleAfter is how long a sync counts: two missed ones, or until
// the next one when nothing syncs regularly.
func controlRepoStaleAfter(options *serveOptions) time.Duration {
	interval := options.checkInterval()
	if interval == 0 {
		return 0
	}
	return 2*interval + time.Minute
}

var urlCredentials = regexp.MustCompile(`://[^/@\s]+@`)

func withoutURLCredentials(text string) string {
	return urlCredentials.ReplaceAllString(text, "://")
}
