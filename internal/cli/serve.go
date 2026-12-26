package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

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
	"app/internal/source"
	"app/internal/web"
)

type serveOptions struct {
	components        map[string]bool
	allComponents     bool
	workspace         string
	addr              string
	pollInterval      time.Duration
	workerConcurrency int
	infoComponent     web.InfoComponent
	apiURL            string
	apiTokenEnv       string
	// webhookSecret is resolved at startup, when the webhook component runs.
	webhookSecret string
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
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	authToken := ""
	if cfg.AuthTokenRef == "env:"+product.EnvAuthToken {
		authToken = env(lookup, product.EnvAuthToken)
	}
	if err := validateServeInfoURLToken(*options, lookup, authToken); err != nil {
		return err
	}
	if options.components["ui"] {
		workspace, err := filepath.Abs(workspacePath)
		if err != nil {
			return fmt.Errorf("resolve workspace path: %w", err)
		}
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			return fmt.Errorf("create workspace %q: %w", workspace, err)
		}
		if err := configureControlRepo(&cfg, bufio.NewReader(in), out); err != nil {
			return err
		}
		if err := config.Save(cfg); err != nil {
			return err
		}
	}

	needsControlRepo := options.components["ui"] || options.components["packages"] ||
		options.components["webhook"] || options.components["poll"]
	var controlRepository *controlrepo.Repository
	if needsControlRepo {
		if cfg.ControlRepo == "" {
			return fmt.Errorf("control repo is not configured; run '"+product.Name+" %s' or set "+product.EnvControlRepo, workspacePath)
		}
		controlRepository, err = controlrepo.Open(cfg.ControlRepo)
		if err != nil {
			return err
		}
		if err := controlRepository.Sync(context.Background()); err != nil {
			return err
		}
		if err := logEffectiveSettings(out, cfg, controlRepository); err != nil {
			return err
		}
	}

	infoNeedsStore := options.components["info"] && options.infoComponent != web.InfoComponentUI
	needsStore := options.components["ui"] || options.components["packages"] || options.components["webhook"] ||
		options.components["poll"] || options.components["worker"] || options.components["maintenance"] || infoNeedsStore
	var store *localdata.Store
	var workspace string
	if needsStore {
		store, workspace, err = openStore(workspacePath)
		if err != nil {
			return err
		}
		defer store.Close()
		indexPackages(context.Background(), cfg, store, out)
	}
	var credentialSettings credentialDefiner
	if controlRepository != nil {
		credentialSettings = controlRepository
	}
	absWorkspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	liveCreds := liveCredentials(absWorkspace, credentialSettings, lookup, auditRecorder(store, out))
	webhookSkipped, webhookReason, err := configureServeWebhook(options, func() (string, error) {
		return webhookSecret(liveCreds, credentialSettings)
	})
	if err != nil {
		return err
	}

	var repositoryGit *source.Git
	var queue *pipelineValidatingQueue
	if store != nil {
		repositoryGit = newGit(workspace, credentialSettings, lookup, store, out)
		queue = &pipelineValidatingQueue{Store: store, validator: repositoryGit}
	}
	duplicateWarningOutput := out
	if options.components["poll"] {
		duplicateWarningOutput = nil
	}
	if store != nil && needsControlRepo {
		if err := refreshConfiguredRepositories(
			context.Background(), controlRepository, store, repositoryGit, duplicateWarningOutput,
		); err != nil {
			return err
		}
	}

	if webhookSkipped {
		fmt.Fprintf(out, "[webhook] Warning: webhook listener disabled because the webhook secret is unavailable (%v); polling will continue. Name the webhook secret under internal_credentials.webhook_secret in the control repo to enable webhooks.\n", webhookReason)
	}
	mux := serveMux(options, cfg, store, queue, repositoryGit, controlRepository, workspace, lookup, authToken, duplicateWarningOutput)

	if options.components["ui"] {
		fmt.Fprintf(out, "[ui] "+product.DisplayName+" local web UI: http://%s/\n", options.addr)
	}
	if options.components["packages"] {
		fmt.Fprintf(out, "[packages] "+product.DisplayName+" package pages: http://%s/packages\n", options.addr)
	}
	if options.components["info"] {
		if options.infoComponent == web.InfoComponentAPI {
			fmt.Fprintf(out, "[info-page] "+product.DisplayName+" diagnostics API: http://%s/info/api/diagnostics\n", options.addr)
		} else {
			fmt.Fprintf(out, "[info-page] "+product.DisplayName+" instance information: http://%s/info/\n", options.addr)
		}
	}
	if options.components["webhook"] {
		fmt.Fprintf(out, "[webhook] GitHub webhook listener: http://%s/github/webhook\n", options.addr)
	}

	var runners []func(context.Context) error
	if options.components["ui"] || options.components["packages"] || options.components["info"] ||
		options.components["webhook"] {
		fmt.Fprintln(out, "Press Ctrl+C to exit.")
		runners = append(runners, func(ctx context.Context) error {
			return runHTTPServer(ctx, options.addr, mux)
		})
	}
	if options.components["poll"] {
		poller := polling.Poller{
			ControlRepo: controlRepository,
			Store:       store,
			Git:         repositoryGit,
			Queue:       queue,
			QueueLimit:  queueLimit(cfg),
			Concurrency: polling.DefaultConcurrency,
			Log:         out,
		}
		runners = append(runners, func(ctx context.Context) error {
			return runPollService(ctx, &poller, options.pollInterval, out, live.Status)
		})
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
			return fmt.Errorf("read worker hostname: %w", err)
		}
		images, err := buildSettings(cfg.ControlRepo)
		if err != nil {
			return err
		}
		runners = append(runners, func(ctx context.Context) error {
			return runWorkerService(ctx, store, workspace, hostname, concurrency, cfg, images, lookup, out)
		})
	}
	if options.components["maintenance"] {
		var control reliabilitySource
		if controlRepository != nil {
			control = controlRepository
		} else if cfg.ControlRepo != "" {
			// Maintenance needs only the control repo's narrowing of retention.
			opened, err := controlrepo.Open(cfg.ControlRepo)
			if err != nil {
				return err
			}
			control = opened
		}
		cleanup := maintenance{store: store, cfg: cfg, out: out, now: time.Now,
			artifactRoot: filepath.Join(workspace, "artifacts"),
			reliability:  reliabilitySettings(cfg, control, &noteLog{out: out, prefix: "[maintenance]"})}
		runners = append(runners, func(ctx context.Context) error {
			return runMaintenanceService(ctx, cleanup)
		})
	}
	return runServeRunners(runners)
}

func parseServeOptions(args []string) (*serveOptions, error) {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		return nil, flag.ErrHelp
	}
	options := &serveOptions{
		addr:          "127.0.0.1:8080",
		pollInterval:  5 * time.Minute,
		infoComponent: web.InfoComponentBoth,
	}
	componentNames := map[string]bool{
		"ui": true, "info": true, "webhook": true, "poll": true, "worker": true,
		"packages": true, "maintenance": true,
	}
	valueFlags := map[string]bool{
		"addr": true, "poll-interval": true, "worker-concurrency": true,
		"component": true, "api-url": true, "api-token-env": true,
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
	pollInterval := flags.Duration("poll-interval", options.pollInterval, "poll interval (for example, 5m)")
	flags.IntVar(&options.workerConcurrency, "worker-concurrency", -1, "number of concurrent build workers")
	infoComponent := flags.String("component", string(options.infoComponent), "info surface: both, api, or ui")
	flags.StringVar(&options.apiURL, "api-url", "", "diagnostics API endpoint used by info UI-only mode")
	flags.StringVar(&options.apiTokenEnv, "api-token-env", "", "environment variable containing the upstream API bearer token")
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
	if *pollInterval <= 0 {
		return nil, fmt.Errorf("poll interval must be a positive Go duration (for example, 5m)")
	}
	options.pollInterval = *pollInterval
	if options.workerConcurrency == 0 || options.workerConcurrency < -1 {
		return nil, fmt.Errorf("worker concurrency must be a positive integer")
	}
	options.infoComponent = web.InfoComponent(*infoComponent)
	if options.infoComponent != web.InfoComponentBoth &&
		options.infoComponent != web.InfoComponentAPI &&
		options.infoComponent != web.InfoComponentUI {
		return nil, fmt.Errorf("invalid info component %q; choose both, api, or ui", *infoComponent)
	}
	if !options.components["info"] && (options.apiURL != "" || options.apiTokenEnv != "" ||
		options.infoComponent != web.InfoComponentBoth) {
		return nil, fmt.Errorf("--component, --api-url, and --api-token-env require the info component")
	}
	if options.components["info"] && options.infoComponent == web.InfoComponentUI {
		if err := validateDiagnosticsURL(options.apiURL); err != nil {
			return nil, err
		}
	} else if options.apiURL != "" || options.apiTokenEnv != "" {
		return nil, fmt.Errorf("--api-url and --api-token-env are only valid with --component ui")
	}
	return options, nil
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
	workspace string,
	lookup config.LookupEnv,
	authToken string,
	out io.Writer,
) http.Handler {
	// The build pages and the package pages are one kind of handler; only the
	// latter reads the package store and converts downloads.
	pages := func() web.Handler {
		handler := web.Handler{
			Store: store, Queue: queue, QueueLimit: queueLimit(cfg), AuthToken: authToken,
			Git:      repositoryGit,
			ShowInfo: options.components["info"] && options.infoComponent != web.InfoComponentAPI,
			Cache:    web.NewResponseCache(time.Second),
		}
		// A nil pointer in the interface would not compare equal to nil.
		if controlRepository != nil {
			handler.Links = controlRepository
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
	var infoHandler http.Handler
	if options.components["info"] {
		var reporter web.OperationalReporter
		if options.infoComponent != web.InfoComponentUI {
			reporter = store
		}
		apiToken := ""
		if options.apiTokenEnv != "" {
			apiToken = env(lookup, options.apiTokenEnv)
		}
		infoHandler = web.InfoHandler{
			Component: options.infoComponent, Operations: reporter, QueueLimit: queueLimit(cfg),
			AuthToken: authToken, DiagnosticsURL: options.apiURL, DiagnosticsToken: apiToken,
			BasePath:        "/info",
			ShowNavigation:  options.components["ui"] && options.infoComponent != web.InfoComponentAPI,
			ShowCredentials: credentialsShown,
		}
	}
	var webhookHandler http.Handler
	if options.components["webhook"] {
		webhookHandler = github.WebhookHandler{
			Secret: options.webhookSecret, Queue: queue, QueueLimit: queueLimit(cfg), Store: store,
			ControlRepo: controlRepository,
			OnControlRepoSync: func(ctx context.Context) error {
				return refreshConfiguredRepositories(ctx, controlRepository, store, repositoryGit, out)
			},
		}
	}
	return composeServeMux(options, uiHandler, packagesHandler, infoHandler, webhookHandler)
}

func composeServeMux(
	options *serveOptions,
	uiHandler http.Handler,
	packagesHandler http.Handler,
	infoHandler http.Handler,
	webhookHandler http.Handler,
) http.Handler {
	mux := http.NewServeMux()
	if infoHandler != nil {
		mux.HandleFunc("/info", func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, "/info/", http.StatusTemporaryRedirect)
		})
		mux.Handle("/info/", http.StripPrefix("/info", infoHandler))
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
		mux.Handle("/{$}", http.RedirectHandler("/packages", http.StatusTemporaryRedirect))
	} else if infoHandler != nil && options.infoComponent != web.InfoComponentAPI {
		mux.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, "/info/", http.StatusTemporaryRedirect)
		})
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

func runServeRunners(runners []func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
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

func runPollService(
	ctx context.Context,
	poller *polling.Poller,
	interval time.Duration,
	out io.Writer,
	status func(string),
) error {
	fmt.Fprintf(out, "[poll] Git polling service: checking all branches every %s (up to %d repositories concurrently).\n",
		interval, polling.DefaultConcurrency)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		stats, err := poller.Poll(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Errors are written as ordinary lines first so the refreshing
		// status line stays below them and they are never overwritten.
		if err != nil {
			fmt.Fprintf(out, "[poll] Polling errors: %v\n", err)
		}
		status(fmt.Sprintf("[poll] %s Polling complete: checked %d repositories; queued %d builds.",
			time.Now().Format("15:04:05"), stats.Repositories, stats.BuildsQueued))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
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
) error {
	service := &build.Service{
		Workspace: workspace,
		Store:     store,
		Git:       newGit(workspace, images, lookup, store, out),
		Docker:    newExecutionBackend(cfg, func() { fmt.Fprintln(out, "[worker] Docker daemon is unavailable; attempting to start it.") }),
		Images:    images,
		Policies:  images,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: cfg.PackageStoreDir()},
		// Credentials are resolved from the control repo only for stages that ask.
		Credentials: liveCredentials(workspace, images, lookup, auditRecorder(store, out)),
		Registry:    registryLogins{liveCredentials(workspace, images, lookup, auditRecorder(store, out))},
		Summary:     newSummaryRecorder(store, cfg, images, out, "[worker]"),
	}
	fmt.Fprintf(out, "[worker] Build worker started with concurrency %d; waiting for database queue jobs.\n", concurrency)
	var workers sync.WaitGroup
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
					if err != nil {
						health.set(build.WorkerStateUnavailable, err.Error())
					} else {
						health.set(build.WorkerStateReady, "")
					}
				},
				OnBuildFailure: func(job localdata.BuildJob, err error) {
					fmt.Fprintf(out, "[worker] Build queue job %d failed: %v\n", job.ID, err)
				},
				OnBuildBlocked: func(job localdata.BuildJob, err error) {
					fmt.Fprintf(out, "[worker] Build queue job %d is blocked; retry it from the Builds page.\n[worker]   %v\n", job.ID, err)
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

func validateServeInfoURLToken(options serveOptions, lookup config.LookupEnv, authToken string) error {
	if options.apiTokenEnv == "" {
		return nil
	}
	apiToken := env(lookup, options.apiTokenEnv)
	if apiToken == "" {
		return fmt.Errorf("upstream API token environment variable %q is not set", options.apiTokenEnv)
	}
	if authToken == "" {
		return fmt.Errorf(product.EnvAuthToken + " must be set to protect the UI-only proxy when --api-token-env is used")
	}
	endpoint, _ := url.Parse(options.apiURL)
	if endpoint.Scheme != "https" {
		return fmt.Errorf("--api-token-env requires an https --api-url")
	}
	return nil
}
