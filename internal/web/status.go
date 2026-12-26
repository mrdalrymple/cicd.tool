package web

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"time"

	"app/internal/build"
	"app/internal/product"
)

type OperationalReporter interface {
	BuildOperationalStats(context.Context, time.Time) (build.OperationalStats, error)
}

// StatusSurface says which parts of the status component a server serves.
type StatusSurface string

const (
	StatusBoth StatusSurface = "both"
	StatusAPI  StatusSurface = "api"
	// StatusPage serves the page alone, reading the API of another server.
	StatusPage StatusSurface = "page"
)

// Paths of the status page and its API.
const (
	StatusPath    = "/status"
	StatusAPIPath = "/api/status"
)

// StatusHandler serves the Status tab: how this server is doing (the queue,
// workers, control-repo updates and build start patterns) and its API.
type StatusHandler struct {
	Surface    StatusSurface
	Operations OperationalReporter
	QueueLimit int
	AuthToken  string
	// BasePath is as in Handler.
	BasePath string
	// UpstreamURL is the status API a page-only server reads, and
	// UpstreamToken the bearer token it sends there.
	UpstreamURL    string
	UpstreamToken  string
	ShowNavigation bool
	// ShowCredentials adds the credentials tab, when this server serves it.
	ShowCredentials bool
	// ShowReliability adds the Reliability tab, as on the other pages.
	ShowReliability func() bool
}

func (h StatusHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	surface := h.Surface
	if surface == "" {
		surface = StatusBoth
	}
	if surface != StatusBoth && surface != StatusAPI && surface != StatusPage {
		http.Error(writer, "invalid status surface configuration", http.StatusInternalServerError)
		return
	}
	servesUI := surface != StatusAPI
	if !(request.URL.Path == StatusPath && request.Method == http.MethodGet && servesUI) &&
		!authorized(request, h.AuthToken) {
		writer.Header().Set("WWW-Authenticate", `Bearer`)
		http.Error(writer, "authentication required", http.StatusUnauthorized)
		return
	}
	switch {
	case request.URL.Path == "/healthz" && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	case request.URL.Path == StatusPath && request.Method == http.MethodGet && servesUI:
		serveStatusPage(writer, h.ShowNavigation, navigationTabs{status: true, credentials: h.ShowCredentials,
			reliability: h.ShowReliability != nil && h.ShowReliability(), basePath: h.BasePath})
	case request.URL.Path == StatusAPIPath && request.Method == http.MethodGet:
		h.status(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (h StatusHandler) status(writer http.ResponseWriter, request *http.Request) {
	if h.Operations != nil {
		stats, err := h.Operations.BuildOperationalStats(request.Context(), time.Now().UTC().AddDate(0, 0, -30))
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		stats.QueueLimit = h.QueueLimit
		writeJSON(writer, http.StatusOK, stats)
		return
	}
	if h.Surface != StatusPage || h.UpstreamURL == "" {
		http.Error(writer, "operational reporting is not configured", http.StatusNotImplemented)
		return
	}
	proxyRequest, err := http.NewRequestWithContext(request.Context(), http.MethodGet, h.UpstreamURL, nil)
	if err != nil {
		http.Error(writer, fmt.Sprintf("create status API request: %v", err), http.StatusInternalServerError)
		return
	}
	if h.UpstreamToken != "" {
		proxyRequest.Header.Set("Authorization", "Bearer "+h.UpstreamToken)
	} else if authorization := request.Header.Get("Authorization"); authorization != "" {
		proxyRequest.Header.Set("Authorization", authorization)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(proxyRequest)
	if err != nil {
		http.Error(writer, fmt.Sprintf("request status API: %v", err), http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		writer.Header().Set("Content-Type", contentType)
	}
	writer.WriteHeader(response.StatusCode)
	if _, err := io.Copy(writer, response.Body); err != nil {
		return
	}
}

func serveStatusPage(writer http.ResponseWriter, showNavigation bool, tabs navigationTabs) {
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>` + product.DisplayName + ` status</title>
<style>
body{font:16px system-ui,sans-serif;color:#222}
section{margin:1.5rem 0}dl{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:.75rem}
dt{font-weight:600}dd{margin:0}table{border-collapse:collapse;width:100%}
th,td{text-align:left;padding:.45rem;border-bottom:1px solid #ddd}
#error{color:#a00}
</style></head>
<body>`))
	if showNavigation {
		writeNavigation(writer, "status", tabs)
	}
	_, _ = fmt.Fprintf(writer, `<main><h1>Status</h1>
<p>How this server is doing: its build queue, workers and recent control-repo updates. Times are in UTC.</p>
<p id="version">Version: `+html.EscapeString(product.BuildDescription())+`</p>
<p id="error" role="status"></p>
<form id="auth-form" hidden>
<label for="auth-token">Bearer token</label>
<input id="auth-token" type="password" autocomplete="off">
<button type="submit">Authenticate</button>
</form>
<section><h2>Recent events (last 10)</h2><ol id="events"></ol><p id="no-events"></p></section>
<section><h2>Build queue</h2><dl id="queue"></dl></section>
<section><h2>Workers</h2><p id="no-workers"></p>
<table><thead><tr><th>Worker</th><th>Status</th><th>Diagnostic</th><th>Last report (UTC)</th></tr></thead>
<tbody id="workers"></tbody></table></section>
<section><h2>Build starts by day and hour (last 30 days)</h2>
<table><thead><tr><th>UTC weekday</th><th>Hour</th><th>Build starts</th></tr></thead><tbody id="starts"></tbody></table>
<p id="no-starts"></p></section>
<section><h2>Queue time (last 30 days)</h2>
<p id="queue-time"></p></section>
<script>
const statusPath = %q;
const error = document.getElementById('error');
const events = document.getElementById('events');
const queue = document.getElementById('queue');
const workers = document.getElementById('workers');
const starts = document.getElementById('starts');
const authForm = document.getElementById('auth-form');
const authTokenInput = document.getElementById('auth-token');
let authToken = '';
authForm.addEventListener('submit', event => {
  event.preventDefault();
  authToken = authTokenInput.value;
  refresh();
});
function addMetric(label, value) {
  const term = document.createElement('dt');
  term.textContent = label;
  const detail = document.createElement('dd');
  detail.textContent = value;
  queue.append(term, detail);
}
async function refresh() {
  try {
    const headers = authToken ? {Authorization: 'Bearer ' + authToken} : {};
    const response = await fetch(statusPath, {headers});
    if (response.status === 401) {
      authForm.hidden = false;
      error.textContent = 'Enter a bearer token to view the status.';
      return;
    }
    if (!response.ok) throw new Error('Request failed (' + response.status + ')');
    const stats = await response.json();
    error.textContent = '';
    authForm.hidden = true;
    authTokenInput.value = '';
    events.replaceChildren();
    queue.replaceChildren();
    workers.replaceChildren();
    starts.replaceChildren();
    for (const event of stats.events || []) {
      const item = document.createElement('li');
      const timestamp = document.createElement('time');
      timestamp.dateTime = event.occurred_at;
      timestamp.textContent = new Date(event.occurred_at).toISOString() + ' - ';
      item.append(timestamp, document.createTextNode(event.message));
      events.append(item);
    }
    document.getElementById('no-events').textContent =
      events.childElementCount ? '' : 'No events recorded.';
    addMetric('Waiting', stats.queue.queued);
    addMetric('Running', stats.queue.running);
    addMetric('Blocked', stats.queue.blocked);
    addMetric('Queue limit', stats.queue_limit);
    addMetric('Succeeded', stats.queue.succeeded);
    addMetric('Failed', stats.queue.failed);
    addMetric('Cancelled', stats.queue.cancelled);
    for (const worker of stats.workers || []) {
      const row = document.createElement('tr');
      let status = worker.status;
      if (worker.status === 'stopped') {
        status = 'Stopped';
      } else if (!worker.reporting) {
        status = 'Not reporting (last state: ' + worker.status + ')';
      } else {
        status = status.charAt(0).toUpperCase() + status.slice(1);
      }
      const detail = worker.detail || (worker.reporting ? '' : 'No recent worker heartbeat.');
      const values = [worker.worker_id, status, detail, new Date(worker.last_seen_at).toISOString()];
      for (const value of values) {
        const cell = document.createElement('td');
        cell.textContent = value;
        row.append(cell);
      }
      workers.append(row);
    }
    document.getElementById('no-workers').textContent =
      workers.childElementCount ? '' : 'No workers have reported in the last 24 hours.';
    for (const bucket of stats.build_starts_by_hour) {
      const row = document.createElement('tr');
      for (const value of [bucket.weekday, String(bucket.hour).padStart(2, '0') + ':00', bucket.count]) {
        const cell = document.createElement('td');
        cell.textContent = value;
        row.append(cell);
      }
      starts.append(row);
    }
    document.getElementById('no-starts').textContent =
      stats.build_starts_by_hour.length ? '' : 'No build starts recorded in this period.';
    document.getElementById('queue-time').textContent = stats.queue_wait_samples
      ? (stats.average_queue_time_seconds / 60).toFixed(1) + ' minutes average (' +
        stats.queue_wait_samples + ' started builds)'
      : 'No queue-time samples recorded in this period.';
  } catch (cause) {
    error.textContent = 'Could not load the status: ' + cause.message;
  }
}
refresh();
setInterval(refresh, 30000);
</script></main></body></html>`, tabs.basePath+StatusAPIPath)
}
