package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"app/internal/product"
)

// Local mode runs a control repo on one machine, whatever the control repo or
// the other deployment settings say: stages run in this machine's Docker, and
// nothing is written to a system that others share. Anything that writes to a
// shared system must be off when Config.Local is set. Reading is allowed.

// Where the control repo's path or URL was given, weakest first.
const (
	givenInFile = iota
	givenInEnvironment
	givenAsFlag
)

// LocalRequested returns what the environment (or the --local flag, which is
// passed on as the environment variable) says about local mode. given is false
// when it says nothing and config.yaml decides.
func LocalRequested(lookup LookupEnv) (local, given bool, err error) {
	value := environment(lookup, product.EnvLocal)
	if value == "" {
		return false, false, nil
	}
	if local, err = strconv.ParseBool(value); err != nil {
		return false, false, fmt.Errorf("%s (or --local) is %q; use true or false", product.EnvLocal, value)
	}
	return local, true, nil
}

// applyLocal puts local mode's rules over the loaded settings.
func (c *Config) applyLocal(lookup LookupEnv) error {
	requested, given, err := LocalRequested(lookup)
	if err != nil {
		return err
	}
	if given {
		c.Local = requested
	}
	if !c.Local {
		return nil
	}
	if c.ExecutionBackend != "" && c.ExecutionBackend != ExecutionDocker {
		c.replacedBackend, c.ExecutionBackend = c.ExecutionBackend, ExecutionDocker
	}
	// Another store in place of the configured one would look like lost history.
	if c.DatabaseURL != "" {
		return fmt.Errorf("local mode keeps its database in the workspace, but database_url (or %s) is set; remove it, or run without local mode to use that database", product.EnvDatabaseURL)
	}
	if c.PackageStore != "" && !c.inWorkspace(c.PackageStoreDir()) {
		return fmt.Errorf("local mode keeps packages in the workspace, but package_store (or %s) is %q; remove it, or run without local mode to use that store", product.EnvPackageStore, c.PackageStore)
	}
	return nil
}

func (c Config) inWorkspace(path string) bool {
	workspace, err := filepath.Abs(c.Workspace)
	if err != nil {
		return false
	}
	if path, err = filepath.Abs(path); err != nil {
		return false
	}
	relative, err := filepath.Rel(workspace, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// LocalOnce says that local mode applies to this command only: the workspace
// is not a local one, so nothing may be saved to it.
func (c Config) LocalOnce() bool { return c.Local && !c.SavedLocal }

// ReplacedBackend is the execution backend that local mode replaced with
// Docker, or "".
func (c Config) ReplacedBackend() string { return c.replacedBackend }

// ReadsControlRepoFolder says that the control repo is a folder to read as it
// is, uncommitted changes included, and never to sync, commit to or push. That
// is what a path means in local mode. A URL given more explicitly than the path
// wins, and is then cloned into the workspace, never into that folder.
func (c Config) ReadsControlRepoFolder() bool {
	return c.Local && c.ControlRepo != "" && (c.ControlRepoURL == "" || c.pathGiven >= c.urlGiven)
}

// OverrideControlRepo applies a --control-repo flag, which wins over the
// environment and config.yaml.
func (c *Config) OverrideControlRepo(path string) {
	if path != "" {
		c.ControlRepo, c.pathGiven = path, givenAsFlag
	}
}

// NewWorkspace says that a workspace holds neither settings nor data yet.
func NewWorkspace(workspace string) (bool, error) {
	for _, name := range []string{"config.yaml", "data.db"} {
		_, err := os.Stat(filepath.Join(workspace, name))
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("inspect workspace %q: %w", workspace, err)
		}
	}
	return true, nil
}

// SaveLocal makes a workspace a local one. Like SaveControlRepoURL it changes
// nothing else in config.yaml.
func SaveLocal(workspace string) error {
	return change(workspace, func(saved *Config) { saved.SavedLocal = true })
}

// LoadForFolders loads the workspace of builds without a control repo, and
// creates it when there is none. It refuses any other workspace. Only the names
// of Docker contexts are taken from the environment: what else is there is about
// a server.
func LoadForFolders(workspace string, lookup LookupEnv) (Config, error) {
	isNew, err := NewWorkspace(workspace)
	if err != nil {
		return Config{}, err
	}
	if isNew {
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			return Config{}, fmt.Errorf("create workspace %q: %w", workspace, err)
		}
		if err := change(workspace, func(saved *Config) { saved.SavedLocal, saved.FolderBuilds = true, true }); err != nil {
			return Config{}, err
		}
	}
	cfg, err := Load(workspace, "", func(key string) (string, bool) {
		switch {
		case key == product.EnvLocal:
			return "true", true
		case lookup != nil && (key == product.EnvDockerLinuxContext || key == product.EnvDockerWindowsContext):
			return lookup(key)
		}
		return "", false
	})
	if err != nil {
		return Config{}, err
	}
	if !cfg.FolderBuilds || cfg.ControlRepoConfigured() {
		return Config{}, fmt.Errorf("%q is the workspace of a control repo, and a build without one would take over its package versions "+
			"and clean up its history; name another folder with -w or %s, or leave both out to use your own", workspace, product.EnvBuildWorkspace)
	}
	return cfg, nil
}

// RememberControlRepo saves the control repo in use, its folder or otherwise
// its URL, so that later commands find it. It leaves the file alone when that
// names one already.
func (c Config) RememberControlRepo() error {
	saved, err := readConfig(filepath.Join(c.Workspace, "config.yaml"))
	if err != nil {
		return err
	}
	if saved.ControlRepo != "" || saved.ControlRepoURL != "" {
		return nil
	}
	if c.ControlRepoURL != "" && !c.ReadsControlRepoFolder() {
		return SaveControlRepoURL(c.Workspace, c.ControlRepoURL)
	}
	path, err := filepath.Abs(c.ControlRepo)
	if err != nil {
		return fmt.Errorf("resolve control repo path: %w", err)
	}
	return change(c.Workspace, func(saved *Config) { saved.ControlRepo = path })
}

// RememberLinuxEngine saves the Docker context and WSL distro of the Linux
// engine that was found, unless config.yaml names either.
func RememberLinuxEngine(workspace, contextName, distro string) error {
	return change(workspace, func(saved *Config) {
		if saved.Docker.Contexts["linux"] != "" || saved.Docker.WSLDistro != "" {
			return
		}
		if saved.Docker.Contexts == nil {
			saved.Docker.Contexts = make(map[string]string)
		}
		saved.Docker.Contexts["linux"], saved.Docker.WSLDistro = contextName, distro
	})
}

// change edits config.yaml. It reads the file itself rather than a loaded
// Config, so no flag or environment value is written.
func change(workspace string, edit func(*Config)) error {
	saved, err := readConfig(filepath.Join(workspace, "config.yaml"))
	if err != nil {
		return err
	}
	saved.Workspace = workspace
	saved.SavedControlRepoURL = saved.ControlRepoURL
	edit(&saved)
	return Save(saved)
}
