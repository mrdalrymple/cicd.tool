package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"

	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/web"
)

// controlRepoSetup is the first-time setup of a server started with no control
// repo: the setup page submits a URL, which is cloned into the workspace and
// saved to config.yaml, and then the rest of the server starts.
type controlRepoSetup struct {
	workspace string
	// code is printed in the log when the server starts unconfigured, and the
	// form must give it (or the auth token), so that whoever first reaches the
	// port cannot choose what the server runs. It is kept in memory only and
	// stops working once setup succeeds.
	code      string
	authToken string
	out       io.Writer
	checkout  func(ctx context.Context, path, url string) (string, error)

	mu       sync.Mutex
	finished bool
	done     chan struct{}
}

func newControlRepoSetup(workspace, authToken string, out io.Writer) (*controlRepoSetup, error) {
	code := make([]byte, 12)
	if _, err := rand.Read(code); err != nil {
		return nil, fmt.Errorf("generate a setup code: %w", err)
	}
	return &controlRepoSetup{
		workspace: workspace, code: hex.EncodeToString(code), authToken: authToken, out: out,
		checkout: controlrepo.EnsureCheckout, done: make(chan struct{}),
	}, nil
}

// Done is closed once the control repo is cloned and saved.
func (s *controlRepoSetup) Done() <-chan struct{} { return s.done }

func (s *controlRepoSetup) Submit(ctx context.Context, url, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return errors.New("this server is already set up")
	}
	if !s.accepts(code) {
		return web.ErrSetupCode
	}
	if err := controlrepo.ValidateRemoteURL(url); err != nil {
		return err
	}
	path := filepath.Join(s.workspace, config.ControlRepoDir)
	if _, err := s.checkout(ctx, path, url); err != nil {
		return err
	}
	if err := config.SaveControlRepoURL(s.workspace, url); err != nil {
		return err
	}
	s.finished, s.code = true, ""
	fmt.Fprintf(s.out, "[setup] Control repo set to %s and saved in %s; starting.\n",
		url, filepath.Join(s.workspace, "config.yaml"))
	close(s.done)
	return nil
}

func (s *controlRepoSetup) accepts(code string) bool {
	for _, want := range []string{s.code, s.authToken} {
		if want != "" && len(code) == len(want) && subtle.ConstantTimeCompare([]byte(code), []byte(want)) == 1 {
			return true
		}
	}
	return false
}

// swappableHandler lets the HTTP server keep its port while what it serves
// changes from the setup page to the full server.
type swappableHandler struct {
	current atomic.Pointer[http.Handler]
}

func (h *swappableHandler) set(handler http.Handler) { h.current.Store(&handler) }

func (h *swappableHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	(*h.current.Load()).ServeHTTP(writer, request)
}
