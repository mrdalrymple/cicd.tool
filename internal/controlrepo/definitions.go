package controlrepo

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"app/internal/sourcelink"

	"gopkg.in/yaml.v3"
)

// definitionsAge is how long pages use what was read before looking for a new
// commit.
const definitionsAge = 10 * time.Second

// definitions says where the registry defines each repository, in the last
// commit known to be on the control repo's host. The checkout may be ahead of
// it, or be changing.
type definitions struct {
	// mu is a lock of its own, so that pages do not wait for a fetch or push.
	mu      sync.Mutex
	checked time.Time
	remote  string
	sha     string
	lines   map[string]int
	err     error
}

// DefinitionURL returns the web page of the line that defines a repository in
// the control repo, or of the whole file for the control repo itself. It is ""
// for a repository that is not registered, and when the page is not known.
func (r *Repository) DefinitionURL(ctx context.Context, repositoryURL string) (string, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return "", err
	}
	d := &r.definitions
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.checked) >= definitionsAge {
		err := r.readDefinitions(ctx, d)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		d.err, d.checked = err, time.Now()
	}
	if d.err != nil {
		return "", d.err
	}
	key := normalizeRemote(repositoryURL)
	line, registered := d.lines[key]
	if d.sha == "" || !registered && key != normalizeRemote(d.remote) {
		return "", nil
	}
	return sourcelink.FileURL(registry.SourceLinks, d.remote, d.sha, RegistryPath, line), nil
}

func (r *Repository) readDefinitions(ctx context.Context, d *definitions) error {
	// A control repo without a remote, or with nothing pushed, has no pages.
	upstream, err := r.run(ctx, "for-each-ref", "--count=1", "--format=%(objectname)", "refs/remotes/origin")
	if err != nil {
		return err
	}
	if len(upstream) == 0 {
		d.sha = ""
		return nil
	}
	output, err := r.run(ctx, "rev-parse", "--verify", "@{upstream}")
	if err != nil && r.options.AsIs {
		// Such a folder may be on a branch that was never pushed.
		d.sha = ""
		return nil
	}
	if err != nil {
		return fmt.Errorf("find the control repo's last fetched commit: %w", err)
	}
	remote, err := r.RemoteURL(ctx)
	if err != nil {
		return err
	}
	sha := strings.TrimSpace(string(output))
	if sha == d.sha && remote == d.remote {
		return nil
	}
	data, err := r.run(ctx, "show", sha+":"+RegistryPath)
	if err != nil {
		return fmt.Errorf("read the control repo's registry at %s: %w", sha, err)
	}
	lines, err := definitionLines(data)
	if err != nil {
		return fmt.Errorf("parse the control repo's registry at %s: %w", sha, err)
	}
	d.remote, d.sha, d.lines = remote, sha, lines
	return nil
}

// definitionLines returns the line each repository's entry starts on.
func definitionLines(data []byte) (map[string]int, error) {
	var file struct {
		Repositories []yaml.Node `yaml:"repositories"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	lines := make(map[string]int, len(file.Repositories))
	for _, entry := range file.Repositories {
		var registration struct {
			URL string `yaml:"url"`
		}
		if err := entry.Decode(&registration); err != nil {
			return nil, err
		}
		// Of a repository that is listed twice, the first entry counts.
		if key := normalizeRemote(registration.URL); lines[key] == 0 {
			lines[key] = entry.Line
		}
	}
	return lines, nil
}
