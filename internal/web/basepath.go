package web

import (
	"net/http"
	"strings"
)

// basePathPlaceholder precedes every root-relative URL in the assets. It
// becomes the path the server is reached under, such as "/cicd", or nothing.
const basePathPlaceholder = "__BASE_PATH__"

func withBasePath(content, basePath string) string {
	return strings.ReplaceAll(content, basePathPlaceholder, basePath)
}

// StripBasePath serves handler under basePath as well as at the root. The root
// keeps answering for health checks, which reach the server directly, and for
// proxies that remove the path themselves.
func StripBasePath(basePath string, handler http.Handler) http.Handler {
	if basePath == "" {
		return handler
	}
	stripped := http.StripPrefix(basePath, handler)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.Path == basePath:
			root := request.Clone(request.Context())
			root.URL.Path, root.URL.RawPath = "/", ""
			handler.ServeHTTP(writer, root)
		case strings.HasPrefix(request.URL.Path, basePath+"/"):
			stripped.ServeHTTP(writer, request)
		default:
			handler.ServeHTTP(writer, request)
		}
	})
}
