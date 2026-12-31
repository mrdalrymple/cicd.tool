package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"app/internal/activity"
	"app/internal/artifact"
	"app/internal/build"
	"app/internal/buildworker"
	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/github"
	"app/internal/localdata"
	"app/internal/packagestore"
	"app/internal/polling"
	"app/internal/product"
	"app/internal/release"
	"app/internal/source"
	"app/internal/web"
)

type serveOptions struct {
	// basePath is the path of the configured base URL; see web.Handler.
	basePath      string
	components    map[string]bool
	allComponents bool
	workspace     string
	addr          string
	// pollInterval is nil unless it was given; checkInterval is what applies.
	pollInterval      *time.Duration
	workerConcurrency int
	statusSurface     web.StatusSurface
	// statusAPIURL and statusAPITokenEnv let a page-only status component
	// read another server's status API.
	statusAPIURL      string
	statusAPITokenEnv string
	// webhookSecret is resolved at startup, when the webhook component runs.
	webhookSecret string
	// controlRepoURL is --control-repo-url, which wins over the environment
	// and config.yaml.
	controlRepoURL string
	// controlRepo is --control-repo, which wins in the same way.
	controlRepo string
	// autoBuild builds new pushes in local mode, as is done without it.
	autoBuild bool
}

func runServeComponents(args []string, workspaceFlag string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	live := newLiveLine(out)
	out = live
	options, err := parseServeOptions(args)
	if errors.Is(err, flag.ErrHelp) {
		printServeUsage(out)
		return nil
	}
	if err != nil {
		return err
	}
	if options == nil {
		return nil
	}
	options.workspace = workspaceFlag
	workspacePath, err := resolveWorkspace(options.workspace, lookup)
	if err != nil {
		return err
	}
	workspacePath, err = filepath.Abs(workspacePath)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	if options.controlRepo != "" {
		if options.controlRepo, err = filepath.Abs(options.controlRepo); err != nil {
			return fmt.Errorf("resolve control repo path: %w", err)
		}
	}
	cfg.OverrideControlRepoURL(options.controlRepoURL)
	cfg.OverrideControlRepo(options.controlRepo)
	if err := options.applyLocal(cfg); err != nil {
		return err
	}
	options.basePath = cfg.BasePath()
	authToken := ""
	if cfg.AuthTokenRef == "env:"+product.EnvAuthToken {
		authToken = env(lookup, product.EnvAuthToken)
	}
	if err := validateStatusAPIToken(*options, lookup, authToken); err != nil {
		return err
	}

	if saved, err := rememberLocal(workspacePath, lookup); err != nil {
		return err
	} else if saved {
		cfg.SavedLocal = true
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	statusNeedsStore := options.components["status"] && options.statusSurface != web.StatusPage
	needsStore := options.components["ui"] || options.components["packages"] || options.components["webhook"] ||
		options.components["poll"] || options.components["worker"] || options.components["maintenance"] || statusNeedsStore
	var store *localdata.Store
	if needsStore {
		store, _, err = openStore(workspacePath)
		if err != nil {
			return err
		}
		defer store.Close()
	}
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read the host name: %w", err)
	}
	// A nil store in the interface would not compare equal to nil.
	var activityStore activity.Store
	if store != nil {
		activityStore = store
	}
	// It is closed before the store.
	log := activity.New(activityStore, out, hostname)
	defer log.Close()

	needsControlRepo := options.components["ui"] || options.components["packages"] ||
		options.components["webhook"] || options.components["poll"] || options.components["worker"]
	if needsControlRepo && !cfg.ControlRepoConfigured() {
		if !options.components["ui"] {
			return fmt.Errorf("control repo is not configured; set "+product.EnvControlRepoURL+" or --control-repo-url (or "+
				product.EnvControlRepo+" for an existing checkout), or include the ui component to set it up in the browser at %s", options.addr)
		}
		return serveSetupThenAll(ctx, options, cfg, store, lookup, authToken, out, live, log)
	}
	switch {
	case cfg.Local && needsControlRepo:
		if err := prepareLocalControlRepo(cfg, func() error { return checkoutControlRepo(ctx, cfg, out) }); err != nil {
			return err
		}
	case cfg.Local:
	case cfg.ControlRepoURL != "" && needsControlRepo:
		if err := checkoutControlRepo(ctx, cfg, out); err != nil {
			return err
		}
	case options.components["ui"]:
		// A path with no URL works as it always has: a missing checkout is
		// cloned from a remote asked for on the terminal.
		if err := configureControlRepo(&cfg, bufio.NewReader(in), out); err != nil {
			return err
		}
		if err := config.Save(cfg); err != nil {
			return err
		}
	}
	plan, err := prepareServe(options, cfg, store, workspacePath, lookup, authToken, out, live, log)
	if err != nil {
		return err
	}
	runners := plan.runners
	if plan.serveHTTP {
		runners = append([]func(context.Context) error{func(ctx context.Context) error {
			return runHTTPServer(ctx, options.addr, web.StripBasePath(options.basePath, plan.mux))
		}}, runners...)
	}
	defer recordRunning(log, options)()
	return runServeRunners(ctx, runners)
}

// recordRunning records that this server started, and returns what records
// that it stopped.
func recordRunning(log *activity.Log, options *serveOptions) (stopped func()) {
	names := slices.DeleteFunc(slices.Sorted(maps.Keys(options.components)), func(name string) bool { return !options.components[name] })
	record := func(message string) {
		log.Record(context.Background(), activity.Event{Component: activity.Server, Message: message})
	}
	record(fmt.Sprintf("Started version %s with %s.", product.BuildDescription(), strings.Join(names, ", ")))
	return func() { record("Stopped.") }
}

// serveSetupThenAll serves the setup page until a control repo is set, then
// starts everything else on the same address without a restart.
func serveSetupThenAll(
	ctx context.Context,
	options *serveOptions,
	unconfigured config.Config,
	store *localdata.Store,
	lookup config.LookupEnv,
	authToken string,
	out io.Writer,
	live *liveLine,
	log *activity.Log,
) error {
	workspace := unconfigured.Workspace
	setup, err := newControlRepoSetup(workspace, authToken, out)
	if err != nil {
		return err
	}
	var status http.Handler
	if options.components["status"] {
		status = statusHandler(options, store, unconfigured, lookup, authToken, nil, false, nil)
	}
	handler := &swappableHandler{}
	handler.set(web.SetupHandler{Setup: setup, AuthToken: authToken, BasePath: options.basePath, Status: status, Local: unconfigured.Local})
	fmt.Fprintf(out, "[setup] No control repo is configured. Open %s to set one up, with this setup code: %s\n", browseAddress(options.addr), setup.code)
	fmt.Fprintln(out, "[setup] Or restart with "+product.EnvControlRepoURL+" or --control-repo-url set.")
	fmt.Fprintln(out, "Press Ctrl+C to exit.")
	return runServeRunners(ctx, []func(context.Context) error{
		func(ctx context.Context) error {
			return runHTTPServer(ctx, options.addr, web.StripBasePath(options.basePath, handler))
		},
		func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-setup.Done():
			}
			cfg, err := config.Load(workspace, "", lookup)
			if err != nil {
				return err
			}
			cfg.OverrideControlRepoURL(options.controlRepoURL)
			cfg.OverrideControlRepo(options.controlRepo)
			plan, err := prepareServe(options, cfg, store, workspace, lookup, authToken, out, live, log)
			if err != nil {
				return err
			}
			handler.set(plan.mux)
			defer recordRunning(log, options)()
			return runServeRunners(ctx, plan.runners)
		},
	})
}

// browseAddress is the address to open in a browser for a listen address: one
// that listens on every interface is reached through any of them.
func browseAddress(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr + "/"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return "http://<this host>:" + port + "/ (port " + port + " on any of its addresses)"
	}
	return "http://" + addr + "/"
}

// servePlan is what serve runs once its control repo is ready: the HTTP
// handler, whether any component listens, and the background services.
type servePlan struct {
	mux       http.Handler
	serveHTTP bool
	runners   []func(context.Context) error
}

func prepareServe(
	options *serveOptions,
	cfg config.Config,
	store *localdata.Store,
	workspace string,
	lookup config.LookupEnv,
	authToken string,
	out io.Writer,
	live *liveLine,
	log *activity.Log,
) (servePlan, error) {
	var err error
	printLocalMode(out, localMode(cfg, options.autoBuild))
	needsControlRepo := options.components["ui"] || options.components["packages"] ||
		options.components["webhook"] || options.components["poll"]
	var controlRepository *controlrepo.Repository
	if needsControlRepo {
		if !cfg.ControlRepoConfigured() {
			return servePlan{}, fmt.Errorf("control repo is not configured; set "+product.EnvControlRepoURL+" or "+product.EnvControlRepo+" for workspace %s", workspace)
		}
		controlRepository, err = openControlRepo(cfg)
		if err != nil {
			return servePlan{}, err
		}
		if store != nil {
			controlRepository.OnSync = controlRepoReporter(store, controlRepository,
				func() time.Duration { return controlRepoStaleAfter(options) }, out)
		}
		if err := controlRepository.Sync(context.Background()); err != nil {
			return servePlan{}, err
		}
		if err := logEffectiveSettings(out, cfg, controlRepository); err != nil {
			return servePlan{}, err
		}
	}
	if store != nil {
		indexPackages(context.Background(), cfg, store, out)
	}
	var credentialSettings credentialDefiner
	if controlRepository != nil {
		credentialSettings = controlRepository
	}
	liveCreds := liveCredentials(workspace, credentialSettings, lookup, auditRecorder(store, out))
	webhookSkipped, webhookReason, err := configureServeWebhook(options, func() (string, error) {
		return webhookSecret(liveCreds, credentialSettings)
	})
	if err != nil {
		return servePlan{}, err
	}

	var repositoryGit *source.Git
	var queue *pipelineValidatingQueue
	if store != nil {
		repositoryGit = newGit(workspace, cfg.Local, credentialSettings, lookup, store, out, log)
		queue = &pipelineValidatingQueue{Store: store, validator: repositoryGit, activity: log}
	}
	registered := &registrar{control: controlRepository, store: store, out: out}
	if store != nil && needsControlRepo {
		if err := registered.Register(context.Background()); err != nil {
			return servePlan{}, err
		}
	}

	if webhookSkipped && options.checkInterval() == 0 && options.components["poll"] {
		return servePlan{}, fmt.Errorf("--poll-interval 0 turns the regular checks off, but webhooks do not work either, so no change would be noticed: %w", webhookReason)
	}
	if webhookSkipped {
		fmt.Fprintf(out, "[webhook] Warning: webhook listener disabled because the webhook secret is unavailable (%v); regular checks will continue. Name the webhook secret under internal_credentials.webhook_secret in the control repo to enable webhooks.\n", webhookReason)
	}
	var releaser *release.Releaser
	noticesPushes := options.components["poll"] || options.components["webhook"]
	if noticesPushes && !cfg.Local {
		// The components that notice pushes also notice release tags.
		releaser = &release.Releaser{
			Store: store, Git: repositoryGit, Settings: controlRepository, Queue: queue, QueueLimit: queueLimit(cfg), Log: out,
			Promoter: &build.Service{
				Workspace: workspace, Store: store, Git: repositoryGit, Signing: controlRepository,
				Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
				Packages:  packagestore.Local{Root: cfg.PackageStoreDir()},
			},
		}
	}
	plan := servePlan{mux: serveMux(options, cfg, store, queue, repositoryGit, controlRepository, releaser, workspace, lookup, authToken, registered, out, log)}
	if releaser != nil {
		plan.runners = append(plan.runners, releaser.Run)
	}

	if options.components["ui"] {
		fmt.Fprintf(out, "[ui] "+product.DisplayName+" local web UI: http://%s/\n", options.addr)
	}
	if options.components["packages"] {
		fmt.Fprintf(out, "[packages] "+product.DisplayName+" package pages: http://%s/packages\n", options.addr)
	}
	if options.components["status"] {
		if options.statusSurface != web.StatusPage {
			fmt.Fprintf(out, "[status] "+product.DisplayName+" status API: http://%s%s\n", options.addr, web.StatusAPIPath)
		}
		if options.statusSurface != web.StatusAPI {
			fmt.Fprintf(out, "[status] "+product.DisplayName+" status page: http://%s%s\n", options.addr, web.StatusPath)
		}
	}
	if options.components["webhook"] {
		fmt.Fprintf(out, "[webhook] GitHub webhook listener: http://%s/github/webhook\n", options.addr)
	}

	if options.components["ui"] || options.components["packages"] || options.components["status"] ||
		options.components["webhook"] {
		fmt.Fprintln(out, "Press Ctrl+C to exit.")
		plan.serveHTTP = true
	}
	if interval := options.checkInterval(); interval > 0 {
		// Only its events name it, so they do without when it has no remote.
		controlRepoURL, _ := controlRepository.RemoteURL(context.Background())
		poller := &polling.Poller{
			ControlRepo: controlRepository,
			Store:       store,
			Git:         repositoryGit,
			Queue:       queue,
			Interval:    interval,
			QueueLimit:  queueLimit(cfg),
			Activity:    log,
			Status:      live.Status,
			Register:    registered.Register,
			RefreshOnly: cfg.Local && !options.autoBuild,

			ControlRepoURL:   controlRepoURL,
			CloneConcurrency: cfg.CloneConcurrency,
		}
		if releaser != nil {
			poller.OnChecked = releaser.Checked
		}
		clones := cfg.CloneConcurrency
		if clones == 0 {
			clones = polling.DefaultCloneConcurrency
		}
		fmt.Fprintf(out, "[poll] Checking every repository for changes at the start and then once every %s, up to %d at a time; cloning new ones up to %d at a time (clone_concurrency).\n",
			interval, polling.DefaultConcurrency, clones)
		plan.runners = append(plan.runners, poller.Run)
	} else if noticesPushes {
		fmt.Fprintln(out, "[poll] Regular checks are off (--poll-interval 0); a change that no webhook reports is not noticed.")
	}
	if options.components["worker"] {
		concurrency := options.workerConcurrency
		if concurrency == -1 {
			concurrency = cfg.BuildConcurrency
		}
		if concurrency < 1 {
			concurrency = 2
		}
		hostname, err := os.Hostname()
		if err != nil {
			return servePlan{}, fmt.Errorf("read worker hostname: %w", err)
		}
		images, err := buildSettings(cfg)
		if err != nil {
			return servePlan{}, err
		}
		plan.runners = append(plan.runners, func(ctx context.Context) error {
			return runWorkerService(ctx, store, workspace, hostname, concurrency, cfg, images, lookup, out, log)
		})
	}
	if options.components["maintenance"] {
		var control reliabilitySource
		if controlRepository != nil {
			control = controlRepository
		} else if cfg.ControlRepoConfigured() {
			// Maintenance needs only the control repo's narrowing of retention.
			opened, err := openControlRepo(cfg)
			if err != nil {
				return servePlan{}, err
			}
			control = opened
		}
		cleanup := maintenance{store: store, cfg: cfg, out: out, now: time.Now, images: newDockerCLI(cfg),
			artifactRoot: filepath.Join(workspace, "artifacts"),
			reliability:  reliabilitySettings(cfg, control, &noteLog{out: out, prefix: "[maintenance]"})}
		plan.runners = append(plan.runners, func(ctx context.Context) error {
			return runMaintenanceService(ctx, cleanup)
		})
	}
	return plan, nil
}

func parseServeOptions(args []string) (*serveOptions, error) {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		return nil, flag.ErrHelp
	}
	options := &serveOptions{
		addr:          "127.0.0.1:8080",
		statusSurface: web.StatusBoth,
	}
	componentNames := map[string]bool{
		"ui": true, "status": true, "webhook": true, "poll": true, "worker": true,
		"packages": true, "maintenance": true,
	}
	valueFlags := map[string]bool{
		"addr": true, "poll-interval": true, "worker-concurrency": true,
		"status-surface": true, "status-api-url": true, "status-api-token-env": true,
		"control-repo-url": true, "control-repo": true,
	}
	var selected []string
	var positional []string
	var flagArgs []string
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if strings.HasPrefix(arg, "-") {
			flagArgs = append(flagArgs, arg)
			name := strings.TrimLeft(arg, "-")
			hasValue := strings.Contains(name, "=")
			name = strings.SplitN(name, "=", 2)[0]
			if valueFlags[name] && !hasValue {
				if index+1 == len(args) {
					return nil, fmt.Errorf("option --%s requires a value", name)
				}
				index++
				flagArgs = append(flagArgs, args[index])
			}
			continue
		}
		if componentNames[arg] {
			selected = append(selected, arg)
		} else {
			positional = append(positional, arg)
		}
	}

	flags := flag.NewFlagSet(product.Name+" serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&options.addr, "addr", options.addr, "shared HTTP listen address")
	pollInterval := flags.Duration("poll-interval", 0, "how often each repository is checked (for example, 5m)")
	flags.IntVar(&options.workerConcurrency, "worker-concurrency", -1, "number of concurrent build workers")
	statusSurface := flags.String("status-surface", string(options.statusSurface), "status surfaces: both, api, or page")
	flags.StringVar(&options.statusAPIURL, "status-api-url", "", "status API a page-only status component reads")
	flags.StringVar(&options.statusAPITokenEnv, "status-api-token-env", "", "environment variable containing the upstream status API bearer token")
	flags.StringVar(&options.controlRepoURL, "control-repo-url", "", "control repo's Git URL, cloned into the workspace when there is no checkout")
	flags.StringVar(&options.controlRepo, "control-repo", "", "control repo's local checkout")
	flags.BoolVar(&options.autoBuild, "auto-build", false, "build new pushes in local mode")
	if err := flags.Parse(flagArgs); err != nil {
		return nil, err
	}
	if len(positional) > 0 {
		return nil, fmt.Errorf("unknown serve component %q; run '"+product.Name+" serve --help'", positional[0])
	}

	options.components = make(map[string]bool)
	for _, name := range selected {
		if options.components[name] {
			return nil, fmt.Errorf("serve component %q was specified more than once", name)
		}
		options.components[name] = true
	}
	if len(selected) == 0 {
		options.allComponents = true
		for name := range componentNames {
			options.components[name] = true
		}
	}
	flags.Visit(func(given *flag.Flag) {
		if given.Name == "poll-interval" {
			options.pollInterval = pollInterval
		}
	})
	if *pollInterval < 0 || options.pollInterval != nil && *pollInterval == 0 && options.components["poll"] && !options.components["webhook"] {
		return nil, fmt.Errorf("poll interval must be a positive Go duration (for example, 5m); 0 turns the checks off, which needs the webhook component")
	}
	if options.workerConcurrency == 0 || options.workerConcurrency < -1 {
		return nil, fmt.Errorf("worker concurrency must be a positive integer")
	}
	options.statusSurface = web.StatusSurface(*statusSurface)
	if options.statusSurface != web.StatusBoth &&
		options.statusSurface != web.StatusAPI &&
		options.statusSurface != web.StatusPage {
		return nil, fmt.Errorf("invalid --status-surface %q; choose both, api, or page", *statusSurface)
	}
	if !options.components["status"] && (options.statusAPIURL != "" || options.statusAPITokenEnv != "" ||
		options.statusSurface != web.StatusBoth) {
		return nil, fmt.Errorf("--status-surface, --status-api-url, and --status-api-token-env require the status component")
	}
	if options.components["status"] && options.statusSurface == web.StatusPage {
		if err := validateStatusAPIURL(options.statusAPIURL); err != nil {
			return nil, err
		}
	} else if options.statusAPIURL != "" || options.statusAPITokenEnv != "" {
		return nil, fmt.Errorf("--status-api-url and --status-api-token-env are only valid with --status-surface page")
	}
	return options, nil
}

// checkInterval is how often every repository is checked for changes, or 0 for
// never. Webhooks report changes as they happen, so with them the checks only
// catch the ones that got lost.
func (o *serveOptions) checkInterval() time.Duration {
	switch {
	case !o.components["poll"] && !o.components["webhook"]:
		return 0
	case o.pollInterval != nil:
		return *o.pollInterval
	case o.components["webhook"]:
		return time.Hour
	}
	return 5 * time.Minute
}

// configureServeWebhook resolves the webhook secret when the webhook component
// runs. Without one, the default (all components) mode skips the webhook and
// returns why; naming the webhook explicitly is an error.
func configureServeWebhook(options *serveOptions, resolve func() (string, error)) (skipped bool, reason, err error) {
	if !options.components["webhook"] {
		return false, nil, nil
	}
	secret, resolveErr := resolve()
	if resolveErr == nil {
		options.webhookSecret = secret
		return false, nil, nil
	}
	if !options.allComponents {
		return false, nil, fmt.Errorf("cannot start the GitHub webhook listener: the webhook secret is unavailable: %w", resolveErr)
	}
	options.components["webhook"] = false
	return true, resolveErr, nil
}

func serveMux(
	options *serveOptions,
	cfg config.Config,
	store *localdata.Store,
	queue *pipelineValidatingQueue,
	repositoryGit *source.Git,
	controlRepository *controlrepo.Repository,
	releaser *release.Releaser,
	workspace string,
	lookup config.LookupEnv,
	authToken string,
	registered *registrar,
	out io.Writer,
	log *activity.Log,
) http.Handler {
	var control reliabilitySource
	if controlRepository != nil {
		control = controlRepository
	}
	settings := reliabilitySettings(cfg, control, &noteLog{out: out, prefix: "[ui]"})
	reliabilityState := func() web.ReliabilityState {
		effective := settings()
		return web.ReliabilityState{
			Enabled: effective.Enabled.Value, EnabledSource: effective.Enabled.Source,
			RetentionDays: effective.RetentionDays.Value, RetentionSource: effective.RetentionDays.Source,
			Notes: effective.Notes(), External: cfg.Maintenance.IsExternal(config.CleanupReliability),
		}
	}
	// The ui component serves the Reliability tab; it is hidden while the
	// summary is switched off.
	showReliability := func() bool { return options.components["ui"] && settings().Enabled.Value }
	// The build pages and the package pages are one kind of handler; only the
	// latter reads the package store and converts downloads.
	pages := func() web.Handler {
		handler := web.Handler{
			Store: store, Queue: queue, QueueLimit: queueLimit(cfg), AuthToken: authToken,
			BasePath:        options.basePath,
			Local:           cfg.Local,
			Git:             repositoryGit,
			ShowStatus:      options.components["status"] && options.statusSurface != web.StatusAPI,
			Cache:           web.NewResponseCache(time.Second),
			ShowReliability: showReliability,
		}
		// A nil pointer in the interface would not compare equal to nil.
		if controlRepository != nil {
			handler.Links = controlRepository
			if !cfg.Local { // No tag releases anything there.
				handler.ReleaseTags = controlRepository
			}
		}
		return handler
	}
	credentialsShown := options.components["ui"]
	var uiHandler, packagesHandler http.Handler
	if options.components["ui"] {
		handler := pages()
		// A nil pointer in the interface would not compare equal to nil.
		var settings credentialDefiner
		if controlRepository != nil {
			settings = controlRepository
		}
		handler.Credentials = newCredentialPage(workspace, settings, store, lookup)
		handler.Reliability = store
		handler.ReliabilitySettings = reliabilityState
		uiHandler = handler
	}
	if options.components["packages"] {
		handler := pages()
		handler.Packages = packagestore.Local{Root: cfg.PackageStoreDir()}
		// The page itself is on the UI handler; this only keeps the tab bar the same.
		handler.ShowCredentials = credentialsShown
		handler.Conversions = &packagestore.Limiter{}
		if controlRepository != nil {
			handler.Policies = narrowedPolicies{PackagePolicies: controlRepository, cfg: cfg,
				notes: &noteLog{out: out, prefix: "[packages]"}}
		}
		packagesHandler = handler
	}
	var status http.Handler
	if options.components["status"] {
		var links web.ActivityLinks
		if options.statusSurface != web.StatusPage {
			links = activityLinks(cfg, controlRepository, out)
		}
		status = statusHandler(options, store, cfg, lookup, authToken, links, credentialsShown, showReliability)
	}
	var webhookHandler http.Handler
	if options.components["webhook"] {
		handler := github.WebhookHandler{
			Secret: options.webhookSecret, Queue: queue, QueueLimit: queueLimit(cfg), Store: store,
			ControlRepo:       controlRepository,
			OnControlRepoSync: registered.Register,
			Activity:          log,
		}
		if releaser != nil {
			handler.OnTag = releaser.Pushed
		}
		webhookHandler = handler
	}
	return composeServeMux(options, uiHandler, packagesHandler, status, webhookHandler)
}

// activityLinks returns the control repo, which knows the links of the Activity
// page, or nil. The status component alone works without a control repo; when it
// has a checkout, others keep that up to date.
func activityLinks(cfg config.Config, opened *controlrepo.Repository, out io.Writer) web.ActivityLinks {
	if opened == nil && cfg.ControlRepoConfigured() {
		var err error
		if opened, err = openControlRepo(cfg); err != nil {
			fmt.Fprintf(out, "[status] The Activity page has fewer links: %v\n", err)
			return nil
		}
	}
	// A nil pointer in the interface would not compare equal to nil.
	if opened == nil {
		return nil
	}
	return opened
}

// statusHandler serves the Activity and Status tabs and their APIs.
func statusHandler(
	options *serveOptions,
	store *localdata.Store,
	cfg config.Config,
	lookup config.LookupEnv,
	authToken string,
	links web.ActivityLinks,
	credentialsShown bool,
	showReliability func() bool,
) http.Handler {
	var reporter web.OperationalReporter
	var events web.ActivityReader
	// A nil store in the interface would not compare equal to nil.
	if options.statusSurface != web.StatusPage && store != nil {
		reporter, events = store, store
	}
	apiToken := ""
	if options.statusAPITokenEnv != "" {
		apiToken = env(lookup, options.statusAPITokenEnv)
	}
	return web.StatusHandler{
		Surface: options.statusSurface, Operations: reporter, Activity: events, Links: links, Cache: web.NewResponseCache(time.Second), QueueLimit: queueLimit(cfg),
		AuthToken: authToken, BasePath: options.basePath, UpstreamURL: options.statusAPIURL, UpstreamToken: apiToken,
		ShowNavigation:  options.components["ui"] && options.statusSurface != web.StatusAPI,
		ShowCredentials: credentialsShown,
		ShowReliability: showReliability,
		LocalMode:       localMode(cfg, options.autoBuild),
	}
}

func composeServeMux(
	options *serveOptions,
	uiHandler http.Handler,
	packagesHandler http.Handler,
	statusHandler http.Handler,
	webhookHandler http.Handler,
) http.Handler {
	mux := http.NewServeMux()
	if statusHandler != nil {
		for _, path := range []string{web.StatusPath, web.StatusAPIPath, web.ActivityPath, web.ActivityAPIPath} {
			mux.Handle(path, statusHandler)
		}
		// On its own, the status component also answers the health check.
		if uiHandler == nil && packagesHandler == nil {
			mux.Handle("/healthz", statusHandler)
		}
	}
	if webhookHandler != nil {
		mux.Handle("/github/webhook", webhookHandler)
	}
	if packagesHandler != nil {
		paths := []string{"/packages", "/packages/", "/api/packages", "/api/packages/"}
		// On its own, the pages also need their assets and a health check.
		if uiHandler == nil {
			paths = append(paths, "/assets/", "/healthz")
		}
		for _, path := range paths {
			mux.Handle(path, packagesHandler)
		}
	}
	if uiHandler != nil {
		mux.Handle("/", uiHandler)
	} else if packagesHandler != nil {
		mux.Handle("/{$}", http.RedirectHandler(options.basePath+"/packages", http.StatusTemporaryRedirect))
	} else if statusHandler != nil && options.statusSurface != web.StatusAPI {
		mux.Handle("/{$}", http.RedirectHandler(options.basePath+web.StatusPath, http.StatusTemporaryRedirect))
	} else {
		mux.HandleFunc("/", http.NotFound)
	}
	return mux
}

func runHTTPServer(ctx context.Context, addr string, handler http.Handler) error {
	server := &http.Server{Addr: addr, Handler: handler}
	result := make(chan error, 1)
	go func() {
		result <- server.ListenAndServe()
	}()
	select {
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownContext); err != nil {
			_ = server.Close()
			return fmt.Errorf("shut down HTTP server: %w", err)
		}
		if err := <-result; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return ctx.Err()
	}
}

// runServeRunners runs every runner until ctx ends or one fails, which stops
// the others.
func runServeRunners(parent context.Context, runners []func(context.Context) error) error {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	errorsFound := make(chan error, len(runners))
	var group sync.WaitGroup
	for _, runner := range runners {
		group.Add(1)
		go func(run func(context.Context) error) {
			defer group.Done()
			if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				errorsFound <- err
				stop()
			}
		}(runner)
	}
	var runErr error
	select {
	case runErr = <-errorsFound:
	case <-ctx.Done():
	}
	stop()
	group.Wait()
	if runErr == nil {
		select {
		case runErr = <-errorsFound:
		default:
		}
	}
	return runErr
}

func runWorkerService(
	ctx context.Context,
	store *localdata.Store,
	workspace string,
	hostname string,
	concurrency int,
	cfg config.Config,
	images controlSettings,
	lookup config.LookupEnv,
	out io.Writer,
	log *activity.Log,
) error {
	service := newBuildService(cfg, workspace, store, images, lookup, out, "[worker]", log)
	fmt.Fprintf(out, "[worker] Build worker started with concurrency %d; waiting for database queue jobs.\n", concurrency)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		cleanUpDetachedStages(ctx, service, detachedCleanupInterval, out)
	}()
	workers.Add(1)
	go func() {
		defer workers.Done()
		reportComponents(ctx, store, hostname, workerComponents(cfg), build.ComponentCheckInterval, out)
	}()
	for index := 0; index < concurrency; index++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			// The ID must be stable across restarts so each worker slot keeps a
			// single health row instead of adding new ones on every launch.
			workerID := fmt.Sprintf("%s-%d", hostname, index+1)
			health := &workerHealthReporter{store: store, workerID: workerID, out: out}
			health.set(build.WorkerStateStarting, "")
			healthContext, stopHealth := context.WithCancel(ctx)
			healthDone := make(chan struct{})
			go func() {
				defer close(healthDone)
				health.heartbeat(healthContext)
			}()
			defer func() {
				stopHealth()
				<-healthDone
				health.set(build.WorkerStateStopped, "Worker stopped.")
			}()
			runner := buildworker.Worker{
				ID:       workerID,
				Queue:    store,
				Executor: service,
				OnReadiness: func(err error) {
					logWorkerReadiness(out, workerID, err)
					ready := activity.Event{Component: activity.Worker, Message: "Worker " + workerID + " can run builds."}
					if err != nil {
						ready.Problem, ready.Message = true, "Worker "+workerID+" cannot run builds: "+err.Error()
					}
					log.Save(ctx, ready)
					if err != nil {
						health.set(build.WorkerStateUnavailable, err.Error())
					} else {
						health.set(build.WorkerStateReady, "")
					}
				},
				OnBuildStart: func(job localdata.BuildJob) {
					log.Record(ctx, buildEvent(job, build.Run{}, fmt.Sprintf("Worker %s started job %d.", workerID, job.ID)))
				},
				OnBuildEnd: func(job localdata.BuildJob, end buildworker.BuildEnd, run build.Run, err error) {
					log.Record(ctx, buildEndEvent(job, end, run, err))
				},
			}
			for ctx.Err() == nil {
				if err := runner.Run(ctx); err != nil && ctx.Err() == nil {
					fmt.Fprintf(out, "[worker] Build worker %s: %v\n", workerID, err)
					timer := time.NewTimer(time.Second)
					select {
					case <-ctx.Done():
						timer.Stop()
					case <-timer.C:
					}
				}
			}
		}(index)
	}
	<-ctx.Done()
	workers.Wait()
	fmt.Fprintln(out, "[worker] Build worker stopped.")
	return ctx.Err()
}

func buildEvent(job localdata.BuildJob, run build.Run, message string) activity.Event {
	return activity.Event{Component: activity.Worker, Repository: job.Request.RepositoryURL, Commit: job.Request.Commit,
		Job: job.ID, Run: run.ID, Message: message}
}

// buildEndEvent says how a job ended. Why the steps of a build failed is only
// summarized, because their output may hold anything; the build page has it.
func buildEndEvent(job localdata.BuildJob, end buildworker.BuildEnd, run build.Run, err error) activity.Event {
	message := fmt.Sprintf("Job %d ", job.ID)
	why := ""
	if run.Failure != nil {
		why = run.Failure.Summary()
	} else if err != nil {
		why = err.Error()
	}
	problem := false
	switch end {
	case buildworker.BuildReturned:
		message += "went back to the queue, because this server stops."
	case buildworker.BuildLost:
		problem = true
		message += "is no longer held by this worker: " + why
	case buildworker.BuildBlocked:
		problem = true
		message += "is blocked; retry it from the Builds page: " + why
	case buildworker.BuildFailed:
		problem = true
		message += "failed: " + why
	default:
		message += string(end) + "."
	}
	event := buildEvent(job, run, message)
	event.Problem = problem
	return event
}

// detachedCleanupInterval is how often a server looks for stages that were left
// running for a job that has ended. It is one database read when there are none.
const detachedCleanupInterval = 30 * time.Second

// cleanUpDetachedStages regularly ends stages that nothing will come back for.
// A problem that stays the same, such as a cluster out of reach, is logged once.
func cleanUpDetachedStages(ctx context.Context, service interface{ CleanUpDetached(context.Context) error }, every time.Duration, out io.Writer) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	logged := ""
	for {
		problem := ""
		if err := service.CleanUpDetached(ctx); err != nil {
			problem = err.Error()
		}
		if ctx.Err() != nil {
			return
		}
		if problem != "" && problem != logged {
			fmt.Fprintf(out, "[worker] Cleaning up after stopped builds failed and will be tried again: %s\n", problem)
		}
		logged = problem
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type workerHealthReporter struct {
	mu            sync.Mutex
	store         *localdata.Store
	workerID      string
	out           io.Writer
	status        string
	detail        string
	lastReportErr string
}

func (r *workerHealthReporter) set(status, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
	r.detail = detail
	r.reportLocked()
}

func (r *workerHealthReporter) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(build.WorkerHealthHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.mu.Lock()
			r.reportLocked()
			r.mu.Unlock()
		}
	}
}

func (r *workerHealthReporter) reportLocked() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := r.store.UpdateWorkerHealth(ctx, r.workerID, r.status, r.detail)
	if err != nil {
		message := err.Error()
		if message != r.lastReportErr {
			fmt.Fprintf(r.out, "[worker] Could not report health for worker %s: %v\n", r.workerID, err)
		}
		r.lastReportErr = message
		return
	}
	if r.lastReportErr != "" {
		fmt.Fprintf(r.out, "[worker] Health reporting recovered for worker %s.\n", r.workerID)
		r.lastReportErr = ""
	}
}

func logWorkerReadiness(out io.Writer, workerID string, err error) {
	if err != nil {
		fmt.Fprintf(out, "[worker] Build worker %s cannot run builds.\n[worker]   %v\n", workerID, err)
		return
	}
	fmt.Fprintf(out, "[worker] Build worker %s can run builds.\n", workerID)
}

func validateStatusAPIToken(options serveOptions, lookup config.LookupEnv, authToken string) error {
	if options.statusAPITokenEnv == "" {
		return nil
	}
	apiToken := env(lookup, options.statusAPITokenEnv)
	if apiToken == "" {
		return fmt.Errorf("upstream status API token environment variable %q is not set", options.statusAPITokenEnv)
	}
	if authToken == "" {
		return fmt.Errorf(product.EnvAuthToken + " must be set to protect the page-only status proxy when --status-api-token-env is used")
	}
	endpoint, _ := url.Parse(options.statusAPIURL)
	if endpoint.Scheme != "https" {
		return fmt.Errorf("--status-api-token-env requires an https --status-api-url")
	}
	return nil
}

func validateStatusAPIURL(value string) error {
	parsed, err := url.ParseRequestURI(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.Path != web.StatusAPIPath {
		return fmt.Errorf("--status-api-url must be an absolute http(s) URL ending in " + web.StatusAPIPath)
	}
	return nil
}
