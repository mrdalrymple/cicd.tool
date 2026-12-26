package web

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/localdata"
)

//go:embed assets/reliability.html
var reliabilityTemplate string

var reliabilityPage = productPlaceholders.Replace(reliabilityTemplate)

// ReliabilityReports reads the reliability summary.
type ReliabilityReports interface {
	BuildFailures(context.Context, localdata.ReliabilityFilter) ([]localdata.StepFailures, error)
	Infrastructure(context.Context, localdata.ReliabilityFilter) (localdata.InfrastructureReport, error)
	OldestReliabilityDay(context.Context) (string, error)
}

// ReliabilityState is the effective reliability settings, for the page to say
// what it shows and for how long data is kept.
type ReliabilityState struct {
	Enabled       bool   `json:"enabled"`
	EnabledSource string `json:"enabled_source"`
	// RetentionDays is 0 when days are kept forever.
	RetentionDays   int      `json:"retention_days"`
	RetentionSource string   `json:"retention_source"`
	Notes           []string `json:"notes,omitempty"`
	// External is set when the organization's own tooling cleans it up.
	External bool `json:"external"`
}

// reliabilityShown reports whether the tab bar shows the Reliability tab.
func (h Handler) reliabilityShown() bool {
	return h.ShowReliability != nil && h.ShowReliability()
}

// defaultReliabilityDays is how far back the page looks unless asked.
const defaultReliabilityDays = 30

// maxReliabilitySteps bounds the steps one response lists.
const maxReliabilitySteps = 200

func reliabilityElsewhere(writer http.ResponseWriter) {
	http.Error(writer, "the reliability pages are served by the ui component, which this server does not run",
		http.StatusNotFound)
}

func (h Handler) serveReliability(writer http.ResponseWriter, request *http.Request) {
	if h.Reliability == nil {
		reliabilityElsewhere(writer)
		return
	}
	h.servePage(writer, reliabilityPage, "reliability")
}

// reliabilityFilter reads repository, since and until (YYYY-MM-DD, UTC). Without
// dates it covers the last defaultReliabilityDays days.
func reliabilityFilter(request *http.Request, now time.Time) (localdata.ReliabilityFilter, error) {
	query := request.URL.Query()
	filter := localdata.ReliabilityFilter{Repository: query.Get("repository"),
		Since: query.Get("since"), Until: query.Get("until")}
	for name, value := range map[string]string{"since": filter.Since, "until": filter.Until} {
		if value == "" {
			continue
		}
		if _, err := time.Parse(time.DateOnly, value); err != nil {
			return filter, fmt.Errorf("%s %q must be a date such as 2026-06-30", name, value)
		}
	}
	if filter.Since == "" {
		filter.Since = now.UTC().AddDate(0, 0, -defaultReliabilityDays+1).Format(time.DateOnly)
	}
	if filter.Until == "" {
		filter.Until = now.UTC().Format(time.DateOnly)
	}
	if filter.Since > filter.Until {
		return filter, fmt.Errorf("since %s is after until %s", filter.Since, filter.Until)
	}
	return filter, nil
}

// reliabilityRun is the latest run of a row, while its build history lasts.
type reliabilityRun struct {
	ID string `json:"id"`
	// Exists is false once the run was deleted with build history.
	Exists bool `json:"exists"`
	// Summary and Excerpt describe its failure: where, and the end of the
	// failed output.
	Summary string `json:"summary,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
	// PassedOnRetry is the build that later passed with the same inputs, and
	// RebuildReason the reason it was given, while it lasts.
	PassedOnRetry string `json:"passed_on_retry,omitempty"`
	RebuildReason string `json:"rebuild_reason,omitempty"`
}

func (h Handler) latestRun(ctx context.Context, id string) reliabilityRun {
	run := reliabilityRun{ID: id}
	if id == "" {
		return run
	}
	runs, err := h.Store.Runs(ctx, id)
	if err != nil || len(runs) == 0 {
		return run
	}
	run.Exists = true
	if failure := runs[0].Failure; failure != nil {
		run.Excerpt, run.Summary = failure.Excerpt, failure.Summary()
	}
	if run.PassedOnRetry = runs[0].PassedOnRetry; run.PassedOnRetry != "" {
		if passed, err := h.Store.Runs(ctx, run.PassedOnRetry); err == nil && len(passed) > 0 {
			run.RebuildReason = passed[0].RebuildReason
		}
	}
	return run
}

type reliabilityStep struct {
	localdata.StepFailures
	LastRun reliabilityRun `json:"last_run"`
}

func (h Handler) reliabilityAPI(writer http.ResponseWriter, request *http.Request) {
	if h.Reliability == nil {
		reliabilityElsewhere(writer)
		return
	}
	ctx := request.Context()
	switch strings.TrimPrefix(request.URL.Path, "/api/reliability/") {
	case "settings":
		state := ReliabilityState{}
		if h.ReliabilitySettings != nil {
			state = h.ReliabilitySettings()
		}
		oldest, err := h.Reliability.OldestReliabilityDay(ctx)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(writer, http.StatusOK, struct {
			ReliabilityState
			OldestDay string `json:"oldest_day"`
		}{state, oldest})
	case "build-failures":
		filter, err := reliabilityFilter(request, time.Now())
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		kind := request.URL.Query().Get("kind")
		if kind != "" && kind != build.FailureBuild && kind != build.FailureKilled {
			http.Error(writer, fmt.Sprintf("kind %q must be %s or %s", kind, build.FailureBuild, build.FailureKilled),
				http.StatusBadRequest)
			return
		}
		failures, err := h.Reliability.BuildFailures(ctx, filter)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		steps := []reliabilityStep{}
		for _, failure := range failures {
			if kind != "" && failure.Kind != kind {
				continue
			}
			if len(steps) == maxReliabilitySteps {
				break
			}
			steps = append(steps, reliabilityStep{StepFailures: failure, LastRun: h.latestRun(ctx, failure.LastRunID)})
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"since": filter.Since, "until": filter.Until, "steps": steps, "truncated": len(steps) == maxReliabilitySteps,
		})
	case "infrastructure":
		filter, err := reliabilityFilter(request, time.Now())
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		report, err := h.Reliability.Infrastructure(ctx, filter)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		type phase struct {
			localdata.InfrastructureFailures
			LastRun reliabilityRun `json:"last_run"`
		}
		phases := []phase{}
		for _, failure := range report.Failures {
			phases = append(phases, phase{failure, h.latestRun(ctx, failure.LastRunID)})
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"since": filter.Since, "until": filter.Until, "runs": report.Runs, "failures": phases,
		})
	default:
		http.NotFound(writer, request)
	}
}
