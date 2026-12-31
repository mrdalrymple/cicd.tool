package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/localdata"
	"app/internal/product"
)

// extractLocal removes --local (and --local=true|false) from args, wherever it
// is, and returns a lookup that gives its value as the environment variable, so
// that the flag wins over it and every command follows the same rule.
func extractLocal(args []string, lookup config.LookupEnv) ([]string, config.LookupEnv, error) {
	var rest []string
	value := ""
	for _, arg := range args {
		name, given, hasValue := strings.Cut(arg, "=")
		if name != "--local" {
			rest = append(rest, arg)
			continue
		}
		if value != "" {
			return nil, nil, fmt.Errorf("--local was specified more than once")
		}
		if !hasValue {
			given = "true"
		}
		if _, err := strconv.ParseBool(given); err != nil {
			return nil, nil, fmt.Errorf("--local=%s: use --local, --local=true or --local=false", given)
		}
		value = given
	}
	if value == "" {
		return rest, lookup, nil
	}
	return rest, func(key string) (string, bool) {
		if key == product.EnvLocal {
			return value, true
		}
		if lookup == nil {
			return "", false
		}
		return lookup(key)
	}, nil
}

// rememberLocal makes a new workspace a local one when local mode is asked for,
// so that forgetting --local later does not write to shared systems. An
// existing workspace is left as it is. It must run before anything is created
// in the workspace.
func rememberLocal(workspace string, lookup config.LookupEnv) (saved bool, err error) {
	local, _, err := config.LocalRequested(lookup)
	if err != nil || !local {
		return false, err
	}
	isNew, err := config.NewWorkspace(workspace)
	if err != nil || !isNew {
		return false, err
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return false, fmt.Errorf("create workspace %q: %w", workspace, err)
	}
	return true, config.SaveLocal(workspace)
}

// openWorkspace opens the database of a command's workspace, and creates the
// workspace when there is none.
func openWorkspace(workspacePath string, lookup config.LookupEnv) (*localdata.Store, string, error) {
	if _, err := rememberLocal(workspacePath, lookup); err != nil {
		return nil, "", err
	}
	return openStore(workspacePath)
}

// openControlRepo opens the control repo's checkout with the limits that this
// deployment puts on it. Everything that reads a control repo must use it.
func openControlRepo(cfg config.Config) (*controlrepo.Repository, error) {
	return controlrepo.OpenWith(cfg.ControlRepoPath(), controlrepo.Options{
		Local:                cfg.Local,
		AsIs:                 cfg.ReadsControlRepoFolder(),
		IgnoreBaseRegistries: cfg.Locked(config.SettingBaseRegistries),
		IgnoreProxy:          cfg.Locked(config.SettingImageProxy),
	})
}

// prepareLocalControlRepo clones a control repo given by URL, checks that it
// opens, and saves where it is when config.yaml does not say yet.
func prepareLocalControlRepo(cfg config.Config, checkout func() error) error {
	if !cfg.ReadsControlRepoFolder() {
		if err := checkout(); err != nil {
			return err
		}
	}
	if _, err := openControlRepo(cfg); err != nil {
		return err
	}
	if cfg.LocalOnce() {
		return nil
	}
	return cfg.RememberControlRepo()
}

// rememberEngine returns what saves the Linux engine found in WSL to a local
// workspace, or nil when it is not to be saved. WSL stops an idle distro, and
// the engine can only be started again by someone who knows which one it is.
func rememberEngine(cfg config.Config, notice func(string)) func(contextName, distro string) {
	if !cfg.SavedLocal || !cfg.Local || cfg.Docker.Contexts["linux"] != "" || cfg.Docker.WSLDistro != "" {
		return nil
	}
	return func(contextName, distro string) {
		if err := config.RememberLinuxEngine(cfg.Workspace, contextName, distro); err != nil {
			notice(fmt.Sprintf("Could not save which Docker engine was found, so it may not be started again after it stops: %v", err))
			return
		}
		notice("Saved both in config.yaml, so that the engine can be started again after it stops.")
	}
}

// localRegisterError says how to add a repository without the tool, which does
// not change a control repo in local mode.
func localRegisterError(cfg config.Config, repositoryURL string) error {
	file := filepath.Join(cfg.ControlRepoPath(), controlrepo.RegistryPath)
	if cfg.ReadsControlRepoFolder() {
		return fmt.Errorf("%w: add \"- url: %s\" under repositories in %s yourself", controlrepo.ErrLocalRegister, repositoryURL, file)
	}
	return fmt.Errorf("%w: add \"- url: %s\" under repositories in %s in your own checkout of it; --control-repo <that folder> uses the change before you push it",
		controlrepo.ErrLocalRegister, repositoryURL, controlrepo.RegistryPath)
}

// localMode describes local mode as it applies here, one sentence each, or is
// nil when it is off.
func localMode(cfg config.Config, autoBuild bool) []string {
	if !cfg.Local {
		return nil
	}
	source := "saved in config.yaml"
	if cfg.LocalOnce() {
		source = "for this command only"
	}
	stages := "Stages run in this machine's Docker."
	if replaced := cfg.ReplacedBackend(); replaced != "" {
		stages = fmt.Sprintf("Stages run in this machine's Docker; the configured execution_backend, %s, is not used.", replaced)
	}
	lines := []string{
		"Local mode is on (" + source + ").",
		stages,
		"Images are not pushed to a registry, and the control repo is never changed.",
	}
	if cfg.ReadsControlRepoFolder() {
		lines = append(lines, fmt.Sprintf("The control repo is read from %s as it is, with changes that are not committed, and is not synced.", cfg.ControlRepoPath()))
	} else if cfg.ControlRepoURL != "" {
		lines = append(lines, "The control repo is a clone of "+cfg.ControlRepoURL+", so changes count once they are pushed there.")
	}
	if autoBuild {
		return append(lines, "New pushes are built (--auto-build), but release tags release nothing.")
	}
	return append(lines, "New pushes are not built by themselves (--auto-build changes that), and release tags release nothing.")
}

func printLocalMode(out io.Writer, lines []string) {
	for _, line := range lines {
		fmt.Fprintln(out, "[local] "+line)
	}
}

// applyLocal leaves out the webhook, which local mode without --auto-build has
// no use for.
func (o *serveOptions) applyLocal(cfg config.Config) error {
	if !cfg.Local {
		if o.autoBuild {
			return fmt.Errorf("--auto-build only applies in local mode; otherwise new pushes are always built")
		}
		return nil
	}
	if o.autoBuild || !o.components["webhook"] {
		return nil
	}
	if !o.allComponents {
		return fmt.Errorf("local mode does not build pushes by itself, so the webhook component has nothing to do; add --auto-build to build them")
	}
	o.components["webhook"] = false
	return nil
}
