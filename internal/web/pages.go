package web

import (
	_ "embed"
	"net/http"
	"strings"
)

// Page templates contain a navigation placeholder that is replaced by the
// shared tab bar when the Info interface is enabled.
const navigationMarker = "<!--nav-->"

//go:embed assets/index.html
var indexPage string

//go:embed assets/repository.html
var repositoryPage string

func (h Handler) serveIndex(writer http.ResponseWriter) {
	h.servePage(writer, indexPage)
}

func (h Handler) serveRepository(writer http.ResponseWriter, request *http.Request) {
	repositoryID := strings.TrimPrefix(request.URL.Path, "/repositories/")
	if repositoryID == "" || strings.Contains(repositoryID, "/") {
		http.NotFound(writer, request)
		return
	}
	h.servePage(writer, repositoryPage)
}

func (h Handler) servePage(writer http.ResponseWriter, page string) {
	head, tail, _ := strings.Cut(page, navigationMarker)
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(head))
	if h.ShowInfo {
		writeNavigation(writer, "builds")
	}
	_, _ = writer.Write([]byte(tail))
}

func writeNavigation(writer http.ResponseWriter, active string) {
	_, _ = writer.Write([]byte(`<nav class="serve-tabs" aria-label="Primary navigation">
<a href="/"`))
	if active == "builds" {
		_, _ = writer.Write([]byte(` aria-current="page"`))
	}
	_, _ = writer.Write([]byte(`>Builds</a>
<a href="/info/"`))
	if active == "info" {
		_, _ = writer.Write([]byte(` aria-current="page"`))
	}
	_, _ = writer.Write([]byte(`>Instance info</a>
<style>
.serve-tabs{display:flex;gap:1rem;border-bottom:1px solid #bbb;margin-bottom:1.5rem}
.serve-tabs a{padding:.5rem .25rem;color:inherit;text-decoration:none}
.serve-tabs a[aria-current=page]{border-bottom:3px solid #2463a6;font-weight:600}
</style></nav>`))
}
