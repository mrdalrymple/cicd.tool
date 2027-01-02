package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"app/internal/artifact"
	"app/internal/build"
	"app/internal/config"
	"app/internal/credentials"
	"app/internal/filelock"
	"app/internal/imagename"
	"app/internal/localdata"
	"app/internal/packagestore"
	"app/internal/product"
	"app/internal/source"
)

// The build command builds the repository that its user is in, as it is, without
// a control repo.

// buildOptions is what the build command was asked to do.
type buildOptions struct {
	action       string // "", "list" or "clean"
	folder       string
	pipelineFile string
	output       string
	stages       []string
	ask, quiet   bool
	// For clean.
	credentials, all, yes bool
}

func parseBuildOptions(args []string) (buildOptions, error) {
	options := buildOptions{folder: "."}
	if len(args) > 0 && (args[0] == "list" || args[0] == "clean") {
		options.action, args = args[0], args[1:]
	}
	actions := map[string]string{"-f": "", "--file": "", "-o": "", "--output": "", "--stage": "", "--ask": "", "-q": "", "--quiet": "",
		"--credentials": "clean", "--creds": "clean", "--all": "clean", "--yes": "clean", "-y": "clean"}
	folders := 0
	for index := 0; index < len(args); index++ {
		if !strings.HasPrefix(args[index], "-") {
			options.folder = args[index]
			folders++
			continue
		}
		name, value, hasValue := strings.Cut(args[index], "=")
		action, known := actions[name]
		if !known || action != options.action {
			return options, fmt.Errorf("unknown option %q; run '%s'", name, strings.Join(strings.Fields(product.Name+" build "+options.action+" --help"), " "))
		}
		switch name {
		case "-f", "--file", "-o", "--output", "--stage":
			if !hasValue {
				if index++; index == len(args) {
					return options, fmt.Errorf("option %s requires a value", name)
				}
				value = args[index]
			}
			if strings.TrimSpace(value) == "" {
				return options, fmt.Errorf("option %s requires a value", name)
			}
		default:
			if hasValue {
				return options, fmt.Errorf("option %s takes no value", name)
			}
		}
		switch name {
		case "-f", "--file":
			options.pipelineFile = value
		case "-o", "--output":
			options.output = value
		case "--stage":
			options.stages = append(options.stages, value)
		case "--ask":
			options.ask = true
		case "-q", "--quiet":
			options.quiet = true
		case "--credentials", "--creds":
			options.credentials = true
		case "--all":
			options.all = true
		case "--yes", "-y":
			options.yes = true
		}
	}
	if folders > 1 {
		return options, fmt.Errorf("name one folder to build; to name the pipeline file, use -f")
	}
	if options.all && folders > 0 {
		return options, fmt.Errorf("name a folder or use --all, not both")
	}
	return options, nil
}

func printBuildUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` build [folder] [flags]
  `+product.Name+` build list [folder]
  `+product.Name+` build clean [folder] [--credentials] [--all] [--yes]

Build the Git repository you are in, with your uncommitted changes, in this
machine's Docker. It needs no setup, server or control repo, and writes nothing to
your repository. The pipeline is `+product.PipelineFile+` in the folder or its nearest
parent. Paths in it count from the top of the repository.

Signing needs a control repo, so signing stages, and what depends on them, are
skipped and reported.

Flags:
  -f, --file FILE    The pipeline file, if it is another one
  -o, --output DIR   Also copy the packages and the stages' outputs to a folder
  --stage NAME       Run only this stage and those it needs; can be repeated
  --ask              Ask for the credentials that stages need, and save them
  -q, --quiet        Show the output of steps only when a stage fails
  -w, --workspace    Where builds and packages are kept (or `+product.EnvBuildWorkspace+`);
                     a folder of your own by default

Commands:
  list               List the recent builds of this repository
  clean              Remove this repository's builds, logs, packages and images.
                     --credentials (or --creds) also removes its saved credentials,
                     --all does it for every repository, and --yes does not ask

Credentials are read from `+product.EnvCredentialNamespace+`<STORE>_<ID>, such as
`+product.EnvCredentialNamespace+`TEAM_NPM_TOKEN for team/npm-token, or _USERNAME and _PASSWORD after
it for a login, and otherwise from those that --ask saved for this repository.

Examples:
  `+product.Name+` build
  `+product.Name+` build ../service --stage test -q
  `+product.Name+` build -o out`)
}

// folderWorkspace returns the data folder of builds without a control repo.
func folderWorkspace(explicit string, lookup config.LookupEnv) (string, error) {
	workspace := strings.TrimSpace(explicit)
	if workspace == "" {
		workspace = strings.TrimSpace(env(lookup, product.EnvBuildWorkspace))
	}
	if workspace == "" {
		root, err := userDataFolder(lookup)
		if err != nil {
			return "", fmt.Errorf("find your data folder: %w; name one with -w or %s", err, product.EnvBuildWorkspace)
		}
		workspace = filepath.Join(root, product.Name)
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path: %w", err)
	}
	return workspace, nil
}

// userDataFolder is where programs keep data of this user on this machine.
func userDataFolder(lookup config.LookupEnv) (string, error) {
	if runtime.GOOS == "windows" {
		if folder := env(lookup, "LOCALAPPDATA"); filepath.IsAbs(folder) {
			return folder, nil
		}
		return "", errors.New("LOCALAPPDATA is not set")
	}
	if folder := env(lookup, "XDG_DATA_HOME"); filepath.IsAbs(folder) {
		return folder, nil
	}
	home := env(lookup, "HOME")
	if !filepath.IsAbs(home) {
		return "", errors.New("HOME is not set")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support"), nil
	}
	return filepath.Join(home, ".local", "share"), nil
}

// folderBuilds is the data folder of builds without a control repo, opened.
type folderBuilds struct {
	cfg   config.Config
	store *localdata.Store
	// docker is the engine's command line, for the images.
	docker   stageImageEngine
	packages packagestore.Local
	lookup   config.LookupEnv
}

// openFolderBuilds opens the data folder, and creates it if create is set. It
// returns nil when there is none.
func openFolderBuilds(workspace string, create bool, lookup config.LookupEnv) (*folderBuilds, error) {
	if !create {
		if isNew, err := config.NewWorkspace(workspace); err != nil || isNew {
			return nil, err
		}
	}
	cfg, err := config.LoadForFolders(workspace, lookup)
	if err != nil {
		return nil, err
	}
	store, _, err := openStore(workspace)
	if err != nil {
		return nil, err
	}
	return &folderBuilds{cfg: cfg, store: store, docker: newDockerCLI(cfg), lookup: lookup,
		packages: packagestore.Local{Root: cfg.PackageStoreDir()}}, nil
}

func (b *folderBuilds) artifacts() string { return filepath.Join(b.cfg.Workspace, "artifacts") }

func (b *folderBuilds) logPath(runID string) string {
	return filepath.Join(b.artifacts(), runID, "build.log")
}

// fileID is a repository's ID as part of a file name.
func fileID(repositoryID string) string { return strings.ReplaceAll(repositoryID, ":", "-") }

// lock keeps other builds and cleanups of a repository out.
func (b *folderBuilds) lock(repository build.Repository) (unlock func(), err error) {
	unlock, locked, err := filelock.Try(filepath.Join(b.cfg.Workspace, "locks", fileID(repository.ID)))
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("another build or cleanup of %s is running; wait for it to finish", repository.FullName)
	}
	return unlock, nil
}

// vault holds the saved credentials of one repository. Its key is always the file
// beside it, never a server's.
func (b *folderBuilds) vault(repositoryID string) *credentials.Store {
	return credentials.OpenStore(b.cfg.Workspace, fileID(repositoryID),
		credentials.KeySource{KeyFile: filepath.Join(b.cfg.Workspace, "master.key"), Strict: true, Lookup: b.lookup})
}

// folderImages names the stage images of builds without a control repo.
type folderImages struct{ repository build.Repository }

func (i folderImages) ImageLocation(context.Context, string) (imagename.Location, error) {
	// Two folders may have the same name.
	_, hash, _ := strings.Cut(i.repository.ID, ":")
	name, err := imagename.RepositoryPath(path.Base(i.repository.FullName) + "-" + hash)
	return imagename.Location{Prefix: product.FolderImagePrefix, Layout: imagename.Nested, RepositoryPath: name}, err
}

func (b *folderBuilds) service(repository build.Repository, docker build.Docker) *build.Service {
	return &build.Service{
		Workspace: b.cfg.Workspace, Store: b.store, Docker: docker, Images: folderImages{repository}, ImageUses: b.store,
		Artifacts: artifact.Local{Root: b.artifacts()}, Packages: b.packages,
	}
}

// findPipeline returns the pipeline file to build, and sets in the folder where
// it is in the repository.
func findPipeline(folder *source.Folder, start, file string) (string, error) {
	if file != "" {
		found, err := filepath.Abs(file)
		if err != nil {
			return "", fmt.Errorf("resolve pipeline file: %w", err)
		}
		if info, err := os.Stat(found); err != nil {
			return "", fmt.Errorf("open pipeline file: %w", err)
		} else if info.IsDir() {
			return "", fmt.Errorf("%q is a folder; name the pipeline file in it", file)
		}
		name, inside, err := folder.Inside(found)
		if err != nil {
			return "", err
		}
		if inside {
			folder.PipelineFile = name
		}
		return found, nil
	}
	name, _, err := folder.Inside(start)
	if err != nil {
		return "", err
	}
	var looked []string
	for {
		candidate := path.Join(name, product.PipelineFile)
		found := filepath.Join(folder.Top, filepath.FromSlash(candidate))
		if info, err := os.Stat(found); err == nil && !info.IsDir() {
			folder.PipelineFile = candidate
			return found, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("look for the pipeline: %w", err)
		}
		looked = append(looked, "  "+found)
		if name == "." {
			return "", fmt.Errorf("there is no pipeline here. Looked for:\n%s\nAdd one, or name the file with -f", strings.Join(looked, "\n"))
		}
		name = path.Dir(name)
	}
}

var errBuildStopped = errors.New("the build was stopped")

func runBuild(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			printBuildUsage(out)
			return nil
		}
	}
	options, err := parseBuildOptions(args)
	if err != nil {
		return err
	}
	workspace, err := folderWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	// Closing the terminal stops a build as well, or its container would go on.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// A second Ctrl+C ends the command at once.
	defer context.AfterFunc(ctx, stop)()
	switch options.action {
	case "list":
		return listFolderBuilds(ctx, options, workspace, out, lookup)
	case "clean":
		return cleanFolderBuilds(ctx, options, workspace, in, out, lookup)
	}
	err = buildFolder(ctx, options, workspace, in, out, lookup, nil)
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return errBuildStopped
	}
	return err
}

// buildFolder builds a folder. docker is the engine to use, or nil for this
// machine's.
func buildFolder(ctx context.Context, options buildOptions, workspace string, in io.Reader, out io.Writer, lookup config.LookupEnv, docker build.Docker) (returnErr error) {
	started := time.Now()
	folder, err := source.OpenFolder(ctx, options.folder)
	if err != nil {
		return err
	}
	pipelineFile, err := findPipeline(folder, options.folder, options.pipelineFile)
	if err != nil {
		return err
	}
	if name, inside, err := folder.Inside(workspace); err != nil {
		return err
	} else if inside && name == "." {
		return fmt.Errorf("the repository itself cannot be the workspace; name another folder with -w")
	}
	folder.Exclude = []string{workspace}
	var output *outputFolder
	if options.output != "" {
		if output, err = openOutputFolder(options.output); err != nil {
			return err
		}
		folder.Exclude = append(folder.Exclude, output.path)
	}
	builds, err := openFolderBuilds(workspace, true, lookup)
	if err != nil {
		return err
	}
	defer builds.store.Close()
	unlock, err := builds.lock(folder.Repository)
	if err != nil {
		return err
	}
	defer unlock()
	uncommitted, err := folder.Uncommitted(ctx)
	if err != nil {
		return err
	}

	show := newBuildOutput(out, options.quiet, colorWanted(out, env(lookup, "NO_COLOR")))
	defer func() { _ = show.finish() }()
	base := folder.Commit[:12]
	if uncommitted {
		base += " + uncommitted changes"
	}
	show.Line(0, folder.Repository.FullName, bold)
	show.both(func(s *sheet) { s.add("   "+folder.Top+"   "+base, plain) })
	shownFile := pipelineFile
	if folder.PipelineFile != "" {
		shownFile = folder.PipelineFile
	}
	show.Line(0, "Pipeline  "+shownFile, plain)

	if docker == nil {
		docker = newExecutionBackend(builds.cfg, func() { show.Notice("Docker is not running; starting it.") },
			builds.store.BuildWaiting, show.Notice)
	}
	service := builds.service(folder.Repository, docker)
	service.Progress = show
	personal := credentials.Personal{Lookup: lookup, Saved: builds.vault(folder.Repository.ID), Recorder: auditRecorder(builds.store, out)}
	service.Credentials = personal

	runID, err := build.NewRunID()
	if err != nil {
		return err
	}
	pipeline, err := os.Open(pipelineFile)
	if err != nil {
		return fmt.Errorf("open pipeline file: %w", err)
	}
	defer pipeline.Close()
	request := build.LocalRequest{
		RunID: runID, Repository: folder.Repository, Commit: folder.Commit, Uncommitted: uncommitted, Files: folder,
		Pipeline: pipeline, PipelineName: shownFile, Stages: options.stages,
	}
	if !options.ask {
		request.CheckCredentials = func(names []string) error { return missingCredentials(personal, names) }
	}
	local, err := service.PrepareLocal(ctx, request)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, local.Close()) }()
	if local.Version != nil {
		show.Line(0, "Version   "+local.Version.Full(), plain)
	}
	err = local.Plan(ctx)
	show.Plan(local.Stages)
	if err != nil {
		return explainPlan(err, show, local)
	}
	if err := builds.checkOwner(ctx, folder.Repository, local.Packages); err != nil {
		return err
	}
	if options.ask {
		if err := askForCredentials(ctx, personal, local.Stages, builds.cfg.Workspace, in, out, show); err != nil {
			return err
		}
	}

	show.Line(0, "", plain)
	show.Line(0, "INBOX", bold)
	for _, dependency := range local.Dependencies {
		show.Pair(2, dependency.Package+"@"+dependency.Selector, shortDigest(dependency.Digest), plain)
	}
	if len(local.Dependencies) == 0 {
		show.Line(2, "nothing", dim)
	}
	if err := os.MkdirAll(filepath.Dir(builds.logPath(runID)), 0o700); err != nil {
		return fmt.Errorf("create build log: %w", err)
	}
	log, err := os.OpenFile(builds.logPath(runID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create build log: %w", err)
	}
	defer log.Close()
	show.logTo(log)
	run, buildErr := local.Run(ctx)
	if run.ID == "" { // it was never recorded, so nothing would clean up its log
		return errors.Join(buildErr, log.Close(), os.RemoveAll(filepath.Dir(builds.logPath(runID))))
	}

	// What follows also has to happen after Ctrl+C.
	ctx = context.WithoutCancel(ctx)
	published, err := builds.store.RunPackages(ctx, run.ID)
	if err != nil {
		buildErr = errors.Join(buildErr, err)
	}
	digests := map[string]string{}
	for _, record := range published {
		if record.Role == build.PackagePublished {
			digests[record.Package] = record.Digest
		}
	}
	show.Line(0, "", plain)
	show.Line(0, "OUTBOX", bold)
	for _, made := range local.Packages {
		if made.NotMade == "" && digests[made.Name] == "" {
			made.NotMade = "the build did not finish"
		}
		show.Package(made, digests[made.Name])
	}
	if len(local.Packages) == 0 {
		show.Line(2, "no packages", dim)
	}
	stages, err := builds.store.Stages(ctx, run.ID)
	if err != nil {
		buildErr = errors.Join(buildErr, err)
	}
	if buildErr == nil && output != nil {
		buildErr = output.fill(ctx, builds, local, stages, published)
	}

	show.Line(0, "", plain)
	count := map[string]int{}
	for _, stage := range stages {
		count[stage.Status]++
	}
	summary := fmt.Sprintf(" in %s   %s ran", tookText(time.Since(started)), counted(count["succeeded"]+count["failed"]+count[build.StatusInterrupted], "stage"))
	skipped := 0
	for _, stage := range local.Stages {
		if stage.Skipped != "" {
			skipped++
		}
	}
	if skipped > 0 {
		summary += fmt.Sprintf(", %d skipped", skipped)
	}
	if notRun := count["skipped"] - skipped; notRun > 0 {
		summary += fmt.Sprintf(", %d not run", notRun)
	}
	switch {
	case buildErr == nil:
		show.Line(0, "Succeeded"+summary, green)
	case run.Status == build.StatusInterrupted:
		show.Line(0, "Stopped"+summary, red)
	default:
		show.Line(0, "Failed"+summary, red)
	}
	show.Line(0, "Results   "+filepath.Join(builds.artifacts(), run.ID), plain)
	if output != nil && buildErr == nil {
		show.Line(0, "Copied to "+output.path, plain)
	}
	show.Line(0, "Log       "+builds.logPath(run.ID), plain)
	if buildErr != nil {
		buildErr = explainFailure(run, buildErr)
		show.both(func(s *sheet) { s.end() })
		// main prints the error, so only the log still needs it.
		show.log.line(0, buildErr.Error(), plain)
	}
	if err := show.finish(); err != nil {
		buildErr = errors.Join(buildErr, fmt.Errorf("the build's log is incomplete: %w", err))
	}
	if err := log.Close(); err != nil {
		buildErr = errors.Join(buildErr, fmt.Errorf("close build log: %w", err))
	}
	if err := builds.cleanUp(ctx, folder.Repository); err != nil {
		// The build is what was asked for, and the next one tries this again.
		fmt.Fprintf(out, "Warning: old builds were not cleaned up: %v\n", err)
	}
	return buildErr
}

// checkOwner fails when another repository made a package that this build would
// make. A repository is another one after its remote has changed.
func (b *folderBuilds) checkOwner(ctx context.Context, repository build.Repository, made []build.LocalPackage) error {
	for _, pkg := range made {
		if pkg.NotMade != "" {
			continue
		}
		stored, err := b.packages.Summarize(ctx, pkg.Name)
		if errors.Is(err, packagestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if stored.Owner != packagestore.RepositoryIdentity(repository.URL) {
			return fmt.Errorf("package %s was made by %s. If that is this repository under an earlier address, take the package over, then build again:\n  %s -w \"%s\" package transfer %s \"%s\"",
				pkg.Name, stored.Owner, product.Name, b.cfg.Workspace, pkg.Name, repository.URL)
		}
	}
	return nil
}

func counted(count int, what string) string {
	if count == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", count, what)
}

// missingCredentials says which credentials of a stage are not there and how to
// give them.
func missingCredentials(personal credentials.Personal, names []string) error {
	var missing []string
	for _, name := range names {
		_, _, err := personal.Find(name)
		if err == nil {
			continue
		}
		if !errors.Is(err, credentials.ErrNotSet) {
			return err
		}
		variable, err := credentials.PersonalVariable(name)
		if err != nil {
			return err
		}
		missing = append(missing, fmt.Sprintf("needs credential %s: set %s, or _USERNAME and _PASSWORD after it", name, variable))
	}
	if len(missing) == 0 {
		return nil
	}
	return errors.New(strings.Join(missing, "\n") + "\nor add --ask to be asked for it")
}

// explainPlan says why a build cannot start.
func explainPlan(err error, show *buildOutput, local *build.LocalBuild) error {
	var missing *build.MissingPackagesError
	if errors.As(err, &missing) {
		return fmt.Errorf("this build needs %s, which was not built on this machine.\nBuild the repository that makes it first: %s build <folder>",
			strings.Join(missing.Packages, ", "), product.Name)
	}
	if errors.Is(err, build.ErrNothingToRun) {
		for _, stage := range local.Stages {
			show.StageSkipped(stage.Name, stage.Skipped)
		}
		show.Line(0, "", plain)
	}
	return err
}

// explainFailure is the last thing that a failed build says.
func explainFailure(run build.Run, err error) error {
	failure := run.Failure
	if failure == nil {
		return err
	}
	if failure.Kind == build.FailureInterrupted {
		return errBuildStopped
	}
	var image *build.ImageBuildError
	if errors.As(err, &image) {
		return fmt.Errorf("the image of stage %s could not be built; Docker's output is above", failure.Stage)
	}
	if failure.Step == 0 {
		return err
	}
	command, _, more := strings.Cut(strings.TrimSpace(failure.Command), "\n")
	if more {
		command += " …"
	}
	return fmt.Errorf("stage %s failed in step %d with exit status %d: %s", failure.Stage, failure.Step, failure.ExitStatus, command)
}
