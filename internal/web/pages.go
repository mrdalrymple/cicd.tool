package web

import (
	_ "embed"
	"net/http"
	"strings"

	"app/internal/product"
)

// Page templates contain a navigation placeholder that is replaced by the
// shared tab bar. writeNavigation also owns the shared page layout (content
// width, margins, scrollbar space), so every top-level page lines up when
// switching tabs. Pages must not set their own body width or margins.
const navigationMarker = "<!--nav-->"

//go:embed assets/index.html
var indexTemplate string

//go:embed assets/repository.html
var repositoryTemplate string

//go:embed assets/run.html
var runTemplate string

//go:embed assets/packages.html
var packagesTemplate string

//go:embed assets/credentials.html
var credentialsTemplate string

//go:embed assets/activity.html
var activityTemplate string

//go:embed assets/app.js
var scriptTemplate string

//go:embed assets/app.css
var styleTemplate string

//go:embed assets/api-docs.html
var apiDocsTemplate string

//go:embed assets/openapi.json
var openAPITemplate string

// The embedded assets name the product with these placeholders.
var productPlaceholders = strings.NewReplacer(
	"__PRODUCT__", product.DisplayName,
	"__COMMAND__", product.Name,
)

var (
	indexPage       = productPlaceholders.Replace(indexTemplate)
	repositoryPage  = productPlaceholders.Replace(repositoryTemplate)
	apiDocsPage     = productPlaceholders.Replace(apiDocsTemplate)
	openAPISpec     = productPlaceholders.Replace(openAPITemplate)
	runPage         = productPlaceholders.Replace(runTemplate)
	packagesPage    = productPlaceholders.Replace(packagesTemplate)
	credentialsPage = productPlaceholders.Replace(credentialsTemplate)
	activityPage    = productPlaceholders.Replace(activityTemplate)
	sharedScript    = productPlaceholders.Replace(scriptTemplate)
	sharedStyle     = productPlaceholders.Replace(styleTemplate)
)

func (h Handler) serveIndex(writer http.ResponseWriter) {
	h.serveBuilds(writer, indexPage)
}

func (h Handler) serveAPIDocs(writer http.ResponseWriter) {
	h.servePage(writer, apiDocsPage, "api")
}

func (h Handler) serveOpenAPI(writer http.ResponseWriter) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	spec := openAPISpec
	if h.BasePath != "" {
		servers := `"servers": [{"url": "` + h.BasePath + `"}],` + "\n  "
		spec = strings.Replace(spec, `"paths": {`, servers+`"paths": {`, 1)
	}
	_, _ = writer.Write([]byte(spec))
}

func (h Handler) serveRun(writer http.ResponseWriter, request *http.Request) {
	runID := strings.TrimPrefix(request.URL.Path, "/runs/")
	if runID == "" || strings.Contains(runID, "/") {
		http.NotFound(writer, request)
		return
	}
	h.serveBuilds(writer, runPage)
}

// serveAsset serves the script and styles the pages share.
func serveAsset(writer http.ResponseWriter, request *http.Request, basePath string) {
	var content, contentType string
	switch request.URL.Path {
	case "/assets/app.js":
		content, contentType = sharedScript, "text/javascript; charset=utf-8"
	case "/assets/app.css":
		content, contentType = sharedStyle, "text/css; charset=utf-8"
	default:
		http.NotFound(writer, request)
		return
	}
	writer.Header().Set("Content-Type", contentType)
	// A new release must not run beside the previous release's script.
	writer.Header().Set("Cache-Control", "no-cache")
	_, _ = writer.Write([]byte(withBasePath(content, basePath)))
}

func (h Handler) serveRepository(writer http.ResponseWriter, request *http.Request) {
	repositoryID := strings.TrimPrefix(request.URL.Path, "/repositories/")
	if repositoryID == "" || strings.Contains(repositoryID, "/") {
		http.NotFound(writer, request)
		return
	}
	h.servePage(writer, repositoryPage, "builds")
}

func (h Handler) servePage(writer http.ResponseWriter, page, active string) {
	writePage(writer, page, active, h.tabs())
}

// serveBuilds serves a page that shows builds, with the choice of their style.
func (h Handler) serveBuilds(writer http.ResponseWriter, page string) {
	tabs := h.tabs()
	tabs.buildStyles = true
	writePage(writer, page, "builds", tabs)
}

func (h Handler) tabs() navigationTabs {
	return navigationTabs{
		status: h.ShowStatus, credentials: h.Credentials != nil || h.ShowCredentials,
		reliability: h.reliabilityShown(), basePath: h.BasePath, local: h.Local,
	}
}

// writePage writes a page with the tab bar in its place.
func writePage(writer http.ResponseWriter, page, active string, tabs navigationTabs) {
	head, tail, _ := strings.Cut(withBasePath(page, tabs.basePath), navigationMarker)
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(head))
	writeNavigation(writer, active, tabs)
	_, _ = writer.Write([]byte(tail))
}

func navigationLink(writer http.ResponseWriter, href, label string, current bool) {
	_, _ = writer.Write([]byte(`<a href="` + href + `"`))
	if current {
		_, _ = writer.Write([]byte(` aria-current="page"`))
	}
	_, _ = writer.Write([]byte(">" + label + "</a>\n"))
}

// navigationTabs says which optional tabs a server shows: only those of pages
// it serves.
type navigationTabs struct {
	status, credentials, reliability bool
	// statusOnly leaves out all but the status component's own tabs, on a
	// server without the other pages.
	statusOnly bool
	// local labels every page as one of a server in local mode.
	local bool
	// buildStyles adds the choice of how builds are drawn, which app.js acts on.
	buildStyles bool
	// basePath precedes every link.
	basePath string
}

// writeNavigation writes the tab bar.
func writeNavigation(writer http.ResponseWriter, active string, tabs navigationTabs) {
	_, _ = writer.Write([]byte(`<nav class="serve-tabs" aria-label="Primary navigation">
`))
	if !tabs.statusOnly {
		navigationLink(writer, tabs.basePath+"/", "Builds", active == "builds")
		navigationLink(writer, tabs.basePath+"/packages", "Packages", active == "packages")
	}
	if tabs.status {
		navigationLink(writer, tabs.basePath+StatusPath, "Status", active == "status")
		navigationLink(writer, tabs.basePath+ActivityPath, "Activity", active == "activity")
	}
	if tabs.credentials && !tabs.statusOnly {
		navigationLink(writer, tabs.basePath+"/credentials", "Credentials", active == "credentials")
	}
	if tabs.reliability && !tabs.statusOnly {
		navigationLink(writer, tabs.basePath+"/reliability", "Reliability", active == "reliability")
	}
	if !tabs.statusOnly {
		navigationLink(writer, tabs.basePath+"/api/docs", "API", active == "api")
	}
	if tabs.buildStyles {
		_, _ = writer.Write([]byte(`<label class="build-style">Style <select id="build-style" autocomplete="off" title="How builds are drawn. This browser remembers it."><option value="list">List</option><option value="flow">Flow</option></select></label>
`))
	}
	if tabs.local {
		_, _ = writer.Write([]byte(`<span class="serve-mode" title="Local mode: nothing is written to shared systems">Local</span>
`))
	}
	_, _ = writer.Write([]byte(`<style>
html{overflow-y:scroll}body{max-width:1250px;margin:2rem auto;padding:0 1rem}
.serve-tabs{display:flex;flex-wrap:wrap;gap:0 1rem;border-bottom:1px solid #bbb;margin-bottom:1.5rem}
.serve-tabs a{padding:.5rem .25rem;color:inherit;text-decoration:none}
.serve-tabs a[aria-current=page]{border-bottom:3px solid #2463a6;font-weight:600}
.serve-mode{margin-left:auto;align-self:center;padding:0 .6rem;border:1px solid #9a6700;border-radius:1rem;background:#fff8c5;color:#633c01;font-size:.85rem;font-weight:600}
.build-style{margin-left:auto;align-self:center;font-size:.85rem}.build-style select{font:inherit;padding:.1rem}.build-style+.serve-mode{margin-left:0}
</style></nav>`))
}
