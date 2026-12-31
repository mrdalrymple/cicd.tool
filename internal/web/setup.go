package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"app/internal/product"
)

// SetupPath is where the setup page posts the control repo URL, and where it
// asks whether the server has started yet.
const SetupPath = "/api/setup"

//go:embed assets/setup.html
var setupTemplate string

var setupPage = strings.NewReplacer("__ENV_CONTROL_REPO_URL__", product.EnvControlRepoURL).
	Replace(productPlaceholders.Replace(setupTemplate))

// ErrSetupCode is returned by a Setup's Submit when the setup code is wrong.
var ErrSetupCode = errors.New("the setup code is not right; use the one in this server's log")

// Setup sets up a server that has no control repo yet.
type Setup interface {
	// Submit checks the code, clones the control repo from url and saves it.
	// It returns ErrSetupCode for a wrong code. Once it succeeds, the server
	// starts its other components and later calls fail.
	Submit(ctx context.Context, url, code string) error
}

// SetupHandler serves a server that has no control repo: every page is the
// setup page, the API says it is not configured, and the health check and
// Status tab keep working.
type SetupHandler struct {
	Setup     Setup
	AuthToken string
	// BasePath is as in Handler.
	BasePath string
	// Status serves the Status tab and its API; nil leaves them out.
	Status http.Handler
	// Local is as in Handler.
	Local bool
}

func (h SetupHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	if h.Status != nil && slices.Contains(statusPaths, path) {
		h.Status.ServeHTTP(writer, request)
		return
	}
	if !authorized(request, h.AuthToken) {
		writer.Header().Set("WWW-Authenticate", `Bearer`)
		http.Error(writer, "authentication required", http.StatusUnauthorized)
		return
	}
	switch {
	case path == "/healthz" && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	case path == SetupPath && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"state": "not configured"})
	case path == SetupPath && request.Method == http.MethodPost:
		h.submit(writer, request)
	case strings.HasPrefix(path, "/api/") || path == "/github/webhook":
		writeJSON(writer, http.StatusServiceUnavailable, map[string]string{
			"error": "the control repo is not configured yet; open this server's address in a browser to set it up",
		})
	case strings.HasPrefix(path, "/assets/") && request.Method == http.MethodGet:
		serveAsset(writer, request, h.BasePath)
	case request.Method == http.MethodGet:
		Handler{ShowStatus: h.Status != nil, BasePath: h.BasePath, Local: h.Local}.servePage(writer, setupPage, "builds")
	default:
		http.NotFound(writer, request)
	}
}

func (h SetupHandler) submit(writer http.ResponseWriter, request *http.Request) {
	var form struct {
		URL  string `json:"url"`
		Code string `json:"code"`
	}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 64<<10))
	if err := decoder.Decode(&form); err != nil {
		writeJSON(writer, http.StatusBadRequest, map[string]string{"error": "send a JSON object with url and code"})
		return
	}
	err := h.Setup.Submit(request.Context(), strings.TrimSpace(form.URL), strings.TrimSpace(form.Code))
	switch {
	case errors.Is(err, ErrSetupCode):
		writeJSON(writer, http.StatusForbidden, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(writer, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(writer, http.StatusOK, map[string]string{"state": "starting"})
	}
}
