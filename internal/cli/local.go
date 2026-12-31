package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"app/internal/build"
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

// loadWithControlRepo loads a workspace's settings and puts the --control-repo
// and --control-repo-url flags over them.
func loadWithControlRepo(workspace, path, url string, lookup config.LookupEnv) (config.Config, error) {
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return config.Config{}, err
	}
	if path != "" {
		if path, err = filepath.Abs(path); err != nil {
			return config.Config{}, fmt.Errorf("resolve control repo path: %w", err)
		}
	}
	cfg.OverrideControlRepoURL(url)
	cfg.OverrideControlRepo(path)
	return cfg, nil
}

// prepareControlRepo makes sure that the configured control repo has a checkout
// that opens, and saves where it is when config.yaml does not say yet. Outside
// local mode a URL is not saved: it is a deployment setting, and a saved one
// would only disagree with it later.
func prepareControlRepo(ctx context.Context, cfg *config.Config, in io.Reader, out io.Writer) (*controlrepo.Repository, error) {
	if err := os.MkdirAll(cfg.Workspace, 0o700); err != nil {
		return nil, fmt.Errorf("create workspace %q: %w", cfg.Workspace, err)
	}
	if err := configureControlRepo(ctx, cfg, bufio.NewReader(in), out); err != nil {
		return nil, err
	}
	control, err := openControlRepo(*cfg)
	if err != nil {
		return nil, err
	}
	if cfg.LocalOnce() || !cfg.Local && cfg.ControlRepoURL != "" {
		return control, nil
	}
	return control, cfg.RememberControlRepo()
}

// printWorkspace says where a workspace keeps its data.
func printWorkspace(out io.Writer, cfg config.Config) {
	lines := []string{"Workspace: " + cfg.Workspace}
	if path := cfg.ControlRepoPath(); path != "" {
		lines = append(lines, "Control repo: "+path)
	}
	lines = append(lines,
		"Artifacts: "+filepath.Join(cfg.Workspace, "artifacts"),
		"Database: "+filepath.Join(cfg.Workspace, localdata.DatabaseFile),
		"Config: "+filepath.Join(cfg.Workspace, "config.yaml"))
	for _, line := range lines {
		fmt.Fprintln(out, "[workspace] "+line)
	}
}

// notRegisteredError says how to add a repository, which only a change to the
// control repo does.
func notRegisteredError(cfg config.Config, repositoryURL string) error {
	where := controlrepo.RegistryPath + " in the control repo, and push it"
	if cfg.ReadsControlRepoFolder() {
		where = filepath.Join(cfg.ControlRepoPath(), controlrepo.RegistryPath)
	}
	return fmt.Errorf("%s: %w; add \"- url: %s\" under repositories in %s", repositoryURL, build.ErrNotRegistered, repositoryURL, where)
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

// localMode describes local mode as it applies here, one sentence each, or is
// nil when it is off.
func localMode(cfg config.Config) []string {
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
		"Images are not pushed to a registry.",
	}
	if cfg.ReadsControlRepoFolder() {
		lines = append(lines, fmt.Sprintf("The control repo is read from %s as it is, with changes that are not committed, and is not synced.", cfg.ControlRepoPath()))
	} else if cfg.ControlRepoURL != "" {
		lines = append(lines, "The control repo is a clone of "+cfg.ControlRepoURL+", so changes count once they are pushed there.")
	}
	return lines
}

// localServer is localMode for a server, which also says what is built.
func localServer(cfg config.Config, autoBuild bool) []string {
	lines := localMode(cfg)
	if lines == nil {
		return nil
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
