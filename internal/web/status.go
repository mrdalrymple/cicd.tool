package web

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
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

var statusPaths = []string{StatusPath, StatusAPIPath, ActivityPath, ActivityAPIPath}

// StatusHandler serves the Activity tab and the Status tab: how this server is doing (what is online,
// the queue, control-repo updates and build start patterns) and its API.
type StatusHandler struct {
	Surface    StatusSurface
	Operations OperationalReporter
	// Activity is nil on a page-only server, like Operations.
	Activity ActivityReader
	// Links is optional; without it, links have the default format and
	// repositories have none to their definition.
	Links ActivityLinks
	// Cache is optional; it is used for the activity, which pages poll.
	Cache      *ResponseCache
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
	// LocalMode says what local mode means on this server, a sentence each;
	// it is empty when local mode is off.
	LocalMode []string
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
	isPage := request.URL.Path == StatusPath || request.URL.Path == ActivityPath
	if !(isPage && request.Method == http.MethodGet && servesUI) &&
		!authorized(request, h.AuthToken) {
		writer.Header().Set("WWW-Authenticate", `Bearer`)
		http.Error(writer, "authentication required", http.StatusUnauthorized)
		return
	}
	switch {
	case request.URL.Path == "/healthz" && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	case request.URL.Path == StatusPath && request.Method == http.MethodGet && servesUI:
		serveStatusPage(writer, h.tabs(), h.LocalMode)
	case request.URL.Path == ActivityPath && request.Method == http.MethodGet && servesUI:
		h.serveActivityPage(writer)
	case request.URL.Path == ActivityAPIPath && request.Method == http.MethodGet:
		h.activity(writer, request)
	case request.URL.Path == StatusAPIPath && request.Method == http.MethodGet:
		h.status(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (h StatusHandler) tabs() navigationTabs {
	return navigationTabs{status: true, statusOnly: !h.ShowNavigation, credentials: h.ShowCredentials,
		reliability: h.ShowReliability != nil && h.ShowReliability(), basePath: h.BasePath, local: len(h.LocalMode) > 0}
}

func (h StatusHandler) status(writer http.ResponseWriter, request *http.Request) {
	if h.Operations != nil {
		stats, err := h.Operations.BuildOperationalStats(request.Context(), time.Now().UTC().AddDate(0, 0, -30))
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		stats.QueueLimit = h.QueueLimit
		h.linkUpdates(&stats)
		writeJSON(writer, http.StatusOK, stats)
		return
	}
	h.proxy(writer, request, StatusAPIPath)
}

// linkUpdates adds the changes to the control repo's updates. Without them the
// page still names the commits; the Activity page says why links are missing.
func (h StatusHandler) linkUpdates(stats *build.OperationalStats) {
	page := ""
	for _, component := range stats.Components {
		if component.Name == build.ComponentControlRepo {
			page = component.URL
		}
	}
	if page == "" {
		return
	}
	for index := range stats.Events {
		event := &stats.Events[index]
		event.DiffURL, _ = h.diffURL(page, event.CurrentSHA, event.UpdatedSHA)
	}
}

// proxy answers a page-only server's API request with the answer of the server
// whose API it reads.
func (h StatusHandler) proxy(writer http.ResponseWriter, request *http.Request, path string) {
	if h.Surface != StatusPage || h.UpstreamURL == "" {
		http.Error(writer, "operational reporting is not configured", http.StatusNotImplemented)
		return
	}
	// UpstreamURL names the status API; the other one is beside it.
	upstream := strings.TrimSuffix(h.UpstreamURL, StatusAPIPath) + path
	if request.URL.RawQuery != "" {
		upstream += "?" + request.URL.RawQuery
	}
	proxyRequest, err := http.NewRequestWithContext(request.Context(), http.MethodGet, upstream, nil)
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

func serveStatusPage(writer http.ResponseWriter, tabs navigationTabs, localMode []string) {
	local := ""
	if len(localMode) > 0 {
		local = `<section id="local-mode"><h2>Local mode</h2><ul>`
		for _, line := range localMode {
			local += "<li>" + html.EscapeString(line) + "</li>"
		}
		local += "</ul></section>\n"
	}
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
#components td{vertical-align:top;overflow-wrap:anywhere}
#components p{margin:.25rem 0 0}
#control-repo{border:1px solid #ddd;border-radius:6px;padding:1rem 1.25rem;overflow-wrap:anywhere}
#control-repo h2{margin-top:0}#control-repo p{margin:.4rem 0 0}
#control-repo .repository{font-size:1.25rem;font-weight:600}
#components .muted,#control-repo .muted{color:#555;font-size:.85rem;white-space:pre-wrap}
.state{white-space:nowrap;font-weight:600;color:#57606a}
.state-online{color:#1a7f37}
.state-offline{color:#a00}
</style></head>
<body>`))
	writeNavigation(writer, "status", tabs)
	_, _ = fmt.Fprintf(writer, `<main><h1>Status</h1>
<p>What is online, the build queue and recent control-repo updates. Times are in UTC. What is happening right now is on the <a href="`+tabs.basePath+ActivityPath+`">Activity</a> page.</p>
<p id="version">Version: `+html.EscapeString(product.BuildDescription())+`</p>
<p id="error" role="status"></p>
<form id="auth-form" hidden>
<label for="auth-token">Bearer token</label>
<input id="auth-token" type="password" autocomplete="off">
<button type="submit">Authenticate</button>
</form>
%s<section id="control-repo"><h2>Control repository</h2><div id="control-repo-details"></div></section>
<section><h2>Components</h2>
<table id="components"><thead><tr><th>Component</th><th>Status</th><th>Details</th><th>Last checked</th></tr></thead>
<tbody id="component-rows"></tbody></table></section>
<section><h2>Recent events (last 10)</h2><ol id="events"></ol><p id="no-events"></p></section>
<section><h2>Build queue</h2><dl id="queue"></dl></section>
<section><h2>Build starts by day and hour (last 30 days)</h2>
<table><thead><tr><th>UTC weekday</th><th>Hour</th><th>Build starts</th></tr></thead><tbody id="starts"></tbody></table>
<p id="no-starts"></p></section>
<section><h2>Queue time (last 30 days)</h2>
<p id="queue-time"></p></section>
<script>
const statusPath = %q;
const controlRepoName = %q;
const error = document.getElementById('error');
const events = document.getElementById('events');
const queue = document.getElementById('queue');
const components = document.getElementById('component-rows');
const controlRepo = document.getElementById('control-repo-details');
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
const stateLabels = {online: 'Online', offline: 'Offline', unavailable: 'Not available', unknown: 'No recent check'};
function timeAgo(value) {
  const minutes = Math.floor((Date.now() - new Date(value)) / 60000);
  if (minutes < 1) return 'just now';
  if (minutes < 60) return minutes + ' min ago';
  if (minutes < 48 * 60) return Math.floor(minutes / 60) + ' h ago';
  return Math.floor(minutes / 1440) + ' days ago';
}
function timeElement(value) {
  const time = document.createElement('time');
  time.dateTime = value;
  time.title = new Date(value).toISOString();
  time.textContent = timeAgo(value);
  return time;
}
function linkOrText(text, url) {
  if (!url) return document.createTextNode(text);
  const link = document.createElement('a');
  link.href = url;
  link.textContent = text;
  return link;
}
function stateElement(item) {
  const state = document.createElement('span');
  state.className = 'state state-' + item.state;
  state.textContent = '\u25cf ' + (stateLabels[item.state] || item.state);
  return state;
}
function paragraph(className, ...content) {
  const element = document.createElement('p');
  element.className = className;
  element.append(...content);
  return element;
}
function controlRepoDetails(item) {
  if (!item) return [paragraph('muted', 'No information about the control repository.')];
  const details = [];
  if (item.summary) details.push(paragraph('repository', linkOrText(item.summary, item.url)));
  if (item.version) {
    const commit = document.createElement('code');
    commit.title = item.version;
    commit.append(linkOrText(item.version.slice(0, 12), item.version_url));
    details.push(paragraph('', 'Commit in use: ', commit));
  }
  const state = paragraph('', stateElement(item));
  if (item.checked_at) state.append(' \u00b7 last checked ', timeElement(item.checked_at));
  if (item.last_online_at && item.state !== 'online') {
    state.append(' \u00b7 last online ', timeElement(item.last_online_at));
  }
  details.push(state);
  if (item.detail) details.push(paragraph('muted', item.detail));
  return details;
}
function componentRows(items) {
  return items.map(item => {
    const row = document.createElement('tr');
    const cells = ['td', 'td', 'td', 'td'].map(name => document.createElement(name));
    const several = items.filter(other => other.name === item.name).length > 1;
    cells[0].textContent = item.label + (several && item.reporter ? ' (' + item.reporter + ')' : '');
    cells[1].append(stateElement(item));
    cells[2].append(linkOrText(item.summary, item.url));
    if (item.detail) {
      const detail = document.createElement('p');
      detail.className = 'muted';
      detail.textContent = item.detail;
      cells[2].append(detail);
    }
    if (item.checked_at) cells[3].append(timeElement(item.checked_at));
    if (item.last_online_at && item.state !== 'online') {
      const last = document.createElement('p');
      last.className = 'muted';
      last.append('Last online ', timeElement(item.last_online_at));
      cells[3].append(last);
    }
    row.append(...cells);
    return row;
  });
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
    const items = stats.components || [];
    controlRepo.replaceChildren(...controlRepoDetails(items.find(item => item.name === controlRepoName)));
    components.replaceChildren(...componentRows(items.filter(item => item.name !== controlRepoName)));
    starts.replaceChildren();
    for (const event of stats.events || []) {
      const item = document.createElement('li');
      const timestamp = document.createElement('time');
      timestamp.dateTime = event.occurred_at;
      timestamp.textContent = new Date(event.occurred_at).toISOString() + ' - ';
      item.append(timestamp, linkOrText(event.message, event.diff_url));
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
</script></main></body></html>`, local, tabs.basePath+StatusAPIPath, build.ComponentControlRepo)
}
