package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"app/internal/build"
	"app/internal/product"
)

type OperationalReporter interface {
	BuildOperationalStats(context.Context, time.Time) (build.OperationalStats, error)
}

type InfoComponent string

const (
	InfoComponentBoth InfoComponent = "both"
	InfoComponentAPI  InfoComponent = "api"
	InfoComponentUI   InfoComponent = "ui"
)

type InfoHandler struct {
	Component        InfoComponent
	Operations       OperationalReporter
	QueueLimit       int
	AuthToken        string
	DiagnosticsURL   string
	DiagnosticsToken string
	BasePath         string
	ShowNavigation   bool
	// ShowCredentials adds the credentials tab, when this server serves it.
	ShowCredentials bool
}

func (h InfoHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	component := h.Component
	if component == "" {
		component = InfoComponentBoth
	}
	if component != InfoComponentBoth && component != InfoComponentAPI && component != InfoComponentUI {
		http.Error(writer, "invalid info component configuration", http.StatusInternalServerError)
		return
	}
	servesUI := component != InfoComponentAPI
	if !(request.URL.Path == "/" && request.Method == http.MethodGet && servesUI) &&
		!authorized(request, h.AuthToken) {
		writer.Header().Set("WWW-Authenticate", `Bearer`)
		http.Error(writer, "authentication required", http.StatusUnauthorized)
		return
	}
	servesAPI := component != InfoComponentUI
	switch {
	case request.URL.Path == "/healthz" && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	case request.URL.Path == "/" && request.Method == http.MethodGet && servesUI:
		serveInfoIndex(writer, h.BasePath+"/api/diagnostics", h.ShowNavigation, h.ShowCredentials)
	case request.URL.Path == "/api/diagnostics" && request.Method == http.MethodGet &&
		(servesAPI || component == InfoComponentUI):
		h.diagnostics(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (h InfoHandler) diagnostics(writer http.ResponseWriter, request *http.Request) {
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
	if h.Component != InfoComponentUI || h.DiagnosticsURL == "" {
		http.Error(writer, "operational reporting is not configured", http.StatusNotImplemented)
		return
	}
	proxyRequest, err := http.NewRequestWithContext(request.Context(), http.MethodGet, h.DiagnosticsURL, nil)
	if err != nil {
		http.Error(writer, fmt.Sprintf("create diagnostics API request: %v", err), http.StatusInternalServerError)
		return
	}
	if h.DiagnosticsToken != "" {
		proxyRequest.Header.Set("Authorization", "Bearer "+h.DiagnosticsToken)
	} else if authorization := request.Header.Get("Authorization"); authorization != "" {
		proxyRequest.Header.Set("Authorization", authorization)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(proxyRequest)
	if err != nil {
		http.Error(writer, fmt.Sprintf("request diagnostics API: %v", err), http.StatusBadGateway)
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

func serveInfoIndex(writer http.ResponseWriter, diagnosticsPath string, showNavigation, showCredentials bool) {
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>` + product.DisplayName + ` instance information</title>
<style>
body{font:16px system-ui,sans-serif;color:#222}
section{margin:1.5rem 0}dl{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:.75rem}
dt{font-weight:600}dd{margin:0}table{border-collapse:collapse;width:100%}
th,td{text-align:left;padding:.45rem;border-bottom:1px solid #ddd}
#error{color:#a00}
</style></head>
<body>`))
	if showNavigation {
		writeNavigation(writer, "info", true, showCredentials)
	}
	_, _ = fmt.Fprintf(writer, `<main><h1>`+product.DisplayName+` instance information</h1>
<p>Operational activity for this application instance. Build start times are shown in UTC.</p>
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
const diagnosticsPath = %q;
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
    const response = await fetch(diagnosticsPath, {headers});
    if (response.status === 401) {
      authForm.hidden = false;
      error.textContent = 'Enter a bearer token to view instance information.';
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
    error.textContent = 'Could not load instance information: ' + cause.message;
  }
}
refresh();
setInterval(refresh, 30000);
</script></main></body></html>`, diagnosticsPath)
}
