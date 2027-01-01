package web

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"app/internal/build"
	"app/internal/packagestore"
	"app/internal/release"
	"app/internal/signing"
	"app/internal/sourcelink"
)

type Store interface {
	Repositories(context.Context) ([]build.Repository, error)
	SaveRepository(context.Context, build.Repository) error
	Runs(context.Context, string) ([]build.Run, error)
	RunsForCommit(context.Context, string, string) ([]build.Run, error)
	LatestRunStatuses(context.Context, string) (map[string]string, error)
	RecentRunStatuses(context.Context, string, int) (map[string]string, error)
	Stages(context.Context, string) ([]build.StageRun, error)
	// StageLogsNow returns a stage's output by phase, and the number of the
	// last chunk of live output in it, from which LiveLogAfter goes on.
	StageLogsNow(ctx context.Context, runID, stage string) (map[string]string, map[string]int, bool, error)
	LiveLogAfter(ctx context.Context, runID, stage, phase string, after int) (string, int, error)
	RunPackages(context.Context, string) ([]build.RunPackage, error)
	ReleaseTags(ctx context.Context, repositoryURL string) ([]release.Tag, error)
	RetryReleaseTag(ctx context.Context, repositoryURL, promotion, tag string) (bool, error)
	PackageConsumers(ctx context.Context, name, digest, commit, profile string, limit, offset int) ([]build.PackageConsumer, int, error)
}

type RepositoryGit interface {
	Commits(context.Context, string, string) ([]build.Commit, error)
	// CommitMessage returns the first line of a commit's message, and whether
	// the commit is known here.
	CommitMessage(ctx context.Context, repositoryURL, commit string) (string, bool, error)
	Tags(ctx context.Context, repositoryURL string) ([]release.GitTag, error)
	Refresh(ctx context.Context, repositoryURL string) (build.Repository, error)
}

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
	// BuildJobStates maps each commit of a repository that has a queued,
	// running, or blocked build job to that state.
	BuildJobStates(context.Context, string) (map[string]string, error)
	BuildQueueStats(context.Context) (build.QueueStats, error)
	CancelBuilds(context.Context) (int, error)
	BlockedBuilds(context.Context) ([]build.BlockedBuild, error)
	RetryBlockedBuild(context.Context, string, string) (bool, error)
	DismissBlockedBuild(context.Context, string, string) (bool, error)
}

// ReleaseTags says which tags release a repository, by promotion.
type ReleaseTags interface {
	ReleaseTags(repositoryURL string) (map[string]signing.TagPattern, error)
}

// SourceLinks addresses commit pages on the services hosting repositories.
type SourceLinks interface {
	// CommitURL returns "" for a host without a known page format.
	CommitURL(repositoryURL, sha string) (string, error)
}

type Handler struct {
	Store      Store
	Git        RepositoryGit
	Queue      Queue
	QueueLimit int
	AuthToken  string
	// BasePath is the path browsers reach this server under, such as "/app";
	// empty is the root. Every link on the pages starts with it.
	BasePath string
	// Local labels the pages as those of a server in local mode.
	Local bool
	// HideInfrastructure leaves out on which machine, cluster and pod stages ran.
	HideInfrastructure bool
	// ShowStatus adds the Status tab, when the status page is served.
	ShowStatus bool
	// Links is optional; without it links have the default format.
	Links SourceLinks
	// Cache is optional; without it every request reads the store.
	Cache *ResponseCache
	// Packages is optional; without it the package pages are not found here.
	Packages Packages
	// Policies is optional; without it downloads send what is stored.
	Policies PackagePolicies
	// Conversions bounds the zips made for downloads at once; nil does not.
	Conversions *packagestore.Limiter
	// ReleaseTags is optional; without it build pages do not say which tag
	// releases a build.
	ReleaseTags ReleaseTags
	// Credentials is optional; without it the credentials page is not found.
	Credentials Credentials
	// ShowCredentials adds the credentials tab to a server that does not serve
	// the page itself, such as the packages server beside the UI, so the tab
	// bar looks the same on every page. A server with Credentials shows it
	// regardless.
	ShowCredentials bool
	// Reliability is optional; without it the Reliability pages are not
	// served here.
	Reliability ReliabilityReports
	// ReliabilitySettings gives the effective reliability settings.
	ReliabilitySettings func() ReliabilityState
	// ShowReliability says whether the tab bar shows the Reliability tab: the
	// ui component serves it on this server and the summary is switched on.
	ShowReliability func() bool
}

// commitURL returns "" when there is no link; linkError says if that is
// because the configuration cannot be read.
func (h Handler) commitURL(repositoryURL, sha string) string {
	if h.Links == nil {
		return sourcelink.CommitURL(nil, repositoryURL, sha)
	}
	link, err := h.Links.CommitURL(repositoryURL, sha)
	if err != nil {
		return ""
	}
	return link
}

// linkError is shown on the pages in place of the missing links.
func (h Handler) linkError() string {
	if h.Links == nil {
		return ""
	}
	if _, err := h.Links.CommitURL("", ""); err != nil {
		return err.Error()
	}
	return ""
}

func (h Handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if h.Store == nil {
		http.Error(writer, "web handler is not configured", http.StatusInternalServerError)
		return
	}
	if !authorized(request, h.AuthToken) {
		writer.Header().Set("WWW-Authenticate", `Bearer`)
		http.Error(writer, "authentication required", http.StatusUnauthorized)
		return
	}
	switch {
	case request.URL.Path == "/healthz" && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	case request.URL.Path == "/api/docs" && request.Method == http.MethodGet:
		h.serveAPIDocs(writer)
	case request.URL.Path == "/api/openapi.json" && request.Method == http.MethodGet:
		h.serveOpenAPI(writer)
	case request.URL.Path == "/api/scheduler/cancel" && request.Method == http.MethodPost:
		h.cancel(writer, request)
	case request.URL.Path == "/" && request.Method == http.MethodGet:
		h.serveIndex(writer)
	case (request.URL.Path == "/builds" || strings.HasPrefix(request.URL.Path, "/builds/")) &&
		request.Method == http.MethodGet:
		h.serveIndex(writer)
	case strings.HasPrefix(request.URL.Path, "/runs/") && request.Method == http.MethodGet:
		h.serveRun(writer, request)
	case (request.URL.Path == "/packages" || strings.HasPrefix(request.URL.Path, "/packages/")) &&
		request.Method == http.MethodGet:
		if h.Packages == nil {
			packagesElsewhere(writer)
			return
		}
		h.servePage(writer, packagesPage, "packages")
	case (request.URL.Path == "/api/packages" || strings.HasPrefix(request.URL.Path, "/api/packages/")) &&
		request.Method == http.MethodGet:
		h.packageAPI(writer, request)
	case request.URL.Path == "/credentials" && request.Method == http.MethodGet:
		if h.Credentials == nil {
			credentialsElsewhere(writer)
			return
		}
		h.servePage(writer, credentialsPage, "credentials")
	case (request.URL.Path == "/reliability" || request.URL.Path == "/reliability/infrastructure") &&
		request.Method == http.MethodGet:
		h.serveReliability(writer, request)
	case strings.HasPrefix(request.URL.Path, "/api/reliability/") && request.Method == http.MethodGet:
		h.reliabilityAPI(writer, request)
	case request.URL.Path == "/api/credentials" && request.Method == http.MethodGet:
		h.credentialsAPI(writer, request)
	case strings.HasPrefix(request.URL.Path, "/assets/") && request.Method == http.MethodGet:
		serveAsset(writer, request, h.BasePath)
	case strings.HasPrefix(request.URL.Path, "/repositories/") && request.Method == http.MethodGet:
		h.serveRepository(writer, request)
	case request.URL.Path == "/api/repositories" && request.Method == http.MethodGet:
		h.repositories(writer, request)
	case strings.HasPrefix(request.URL.Path, "/api/repositories/") && request.Method == http.MethodGet:
		h.repositoryAPI(writer, request)
	case request.URL.Path == "/api/runs" && request.Method == http.MethodGet:
		h.runs(writer, request)
	case strings.HasPrefix(request.URL.Path, "/api/runs/") && request.Method == http.MethodGet:
		h.runDetail(writer, request)
	case request.URL.Path == "/api/builds" && request.Method == http.MethodPost:
		h.build(writer, request)
	case strings.HasPrefix(request.URL.Path, "/api/repositories/") && strings.HasSuffix(request.URL.Path, "/refresh") &&
		request.Method == http.MethodPost:
		h.refreshRepository(writer, request)
	case request.URL.Path == "/api/release-tags" && request.Method == http.MethodGet:
		h.releaseTags(writer, request)
	case request.URL.Path == "/api/release-tags/retry" && request.Method == http.MethodPost:
		h.retryReleaseTag(writer, request)
	case request.URL.Path == "/api/builds/blocked" && request.Method == http.MethodGet:
		h.blockedBuilds(writer, request)
	case request.URL.Path == "/api/builds/blocked/retry" && request.Method == http.MethodPost && h.Queue != nil:
		h.resolveBlocked(writer, request, h.Queue.RetryBlockedBuild)
	case request.URL.Path == "/api/builds/blocked/dismiss" && request.Method == http.MethodPost && h.Queue != nil:
		h.resolveBlocked(writer, request, h.Queue.DismissBlockedBuild)
	default:
		http.NotFound(writer, request)
	}
}

func authorized(request *http.Request, authToken string) bool {
	if authToken == "" {
		return true
	}
	const prefix = "Bearer "
	header := strings.TrimSpace(request.Header.Get("Authorization"))
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	token := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	if len(token) != len(authToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(authToken)) == 1
}
