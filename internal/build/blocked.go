package build

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Why a build is blocked. A build blocked before kinds were recorded has none.
const (
	// BlockedPlatform is a stage platform this server can never run as it is
	// set up, so that a retry alone does not help.
	BlockedPlatform = "platform"
	// BlockedPackage is a package that has not been published.
	BlockedPackage = "package"
	// BlockedInfrastructure is anything else that was not ready.
	BlockedInfrastructure = "infrastructure"
)

// BlockedBuild is a queued build held until someone retries or dismisses it.
type BlockedBuild struct {
	RepositoryURL string `json:"repository_url"`
	Commit        string `json:"commit"`
	Kind          string `json:"kind"`
	// Subject is the platform or the packages the build is blocked on.
	Subject string `json:"subject"`
	// Summary and Advice say in plain words what is wrong and what to do about
	// it; Reason is the full error.
	Summary   string    `json:"summary"`
	Advice    string    `json:"advice"`
	Reason    string    `json:"reason"`
	BlockedAt time.Time `json:"blocked_at"`
}

// PlatformUnsupportedError means that this host cannot run a platform at all,
// unlike an engine that is stopped or out of reach.
type PlatformUnsupportedError struct {
	Platform string
	Err      error
}

func (e *PlatformUnsupportedError) Error() string { return e.Err.Error() }
func (e *PlatformUnsupportedError) Unwrap() error { return e.Err }

// MissingPackagesError names the dependencies, as package@selector, that
// nothing published matches. It is an ErrDependencyUnavailable.
type MissingPackagesError struct{ Packages []string }

func (e *MissingPackagesError) Error() string {
	return fmt.Sprintf("%v: nothing published matches %s", ErrDependencyUnavailable, strings.Join(e.Packages, ", "))
}
func (e *MissingPackagesError) Unwrap() error { return ErrDependencyUnavailable }

// ImageBuildError is a stage image that could not be built. Its text has the
// whole output of the build.
type ImageBuildError struct{ Err error }

func (e *ImageBuildError) Error() string { return "build container image: " + e.Err.Error() }
func (e *ImageBuildError) Unwrap() error { return e.Err }

// ClassifyBlocked returns the kind and subject of the error that blocked a build.
func ClassifyBlocked(err error) (kind, subject string) {
	var platform *PlatformUnsupportedError
	var packages *MissingPackagesError
	switch {
	case errors.As(err, &platform):
		return BlockedPlatform, platform.Platform
	case errors.As(err, &packages):
		return BlockedPackage, strings.Join(packages.Packages, ", ")
	default:
		return BlockedInfrastructure, ""
	}
}

// Explain fills in Summary and Advice from the other fields.
func (b *BlockedBuild) Explain() {
	switch b.Kind {
	case BlockedPlatform:
		b.Summary = fmt.Sprintf("This server cannot run %s stages, and the pipeline has one.", b.Subject)
		b.Advice = "Retrying will not help by itself. Run the server on a host that supports this platform, or remove the stage from the pipeline."
	case BlockedPackage:
		b.Summary = fmt.Sprintf("Waiting for a package that has not been published: %s.", b.Subject)
		b.Advice = "Build the repository that publishes it, then retry."
	default:
		cause, _, _ := strings.Cut(b.Reason, "\n")
		cause = strings.TrimPrefix(cause, ErrInfrastructureUnavailable.Error()+": ")
		b.Summary = "The build could not start: " + strings.TrimSpace(cause)
		b.Advice = "Fix this, then retry. The Status page shows what is online."
	}
}
