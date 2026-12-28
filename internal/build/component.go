package build

import (
	"fmt"
	"time"
)

// The parts of the installation that the Status page reports on.
const (
	ComponentControlRepo   = "control_repo"
	ComponentWorkers       = "workers"
	ComponentAgents        = "agents"
	ComponentImagesLinux   = "images_linux"
	ComponentImagesWindows = "images_windows"
)

// Components lists them in the order the page shows them.
var Components = []string{ComponentControlRepo, ComponentWorkers, ComponentAgents,
	ComponentImagesLinux, ComponentImagesWindows}

const (
	ComponentOnline  = "online"
	ComponentOffline = "offline"
	// ComponentUnavailable is something this installation does not have, which
	// is not a fault.
	ComponentUnavailable = "unavailable"
	// ComponentUnknown is something nobody has checked recently.
	ComponentUnknown = "unknown"

	ComponentCheckInterval = time.Minute
	ComponentStaleAfter    = 3 * time.Minute
)

// ComponentHealth is the last check of one part of the installation. The
// process that uses a part checks it and saves the result, because the one that
// serves the Status page may have no access to it.
type ComponentHealth struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	State string `json:"state"`
	// Summary says what the component is, and Detail what is wrong with it.
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
	// Reporter is the machine that checked it, or "" for one that every
	// machine shares.
	Reporter string `json:"reporter,omitempty"`
	URL      string `json:"url,omitempty"`
	// Version is the commit in use, for a component that has one.
	Version      string    `json:"version,omitempty"`
	VersionURL   string    `json:"version_url,omitempty"`
	CheckedAt    time.Time `json:"checked_at,omitzero"`
	LastOnlineAt time.Time `json:"last_online_at,omitzero"`
	// StaleAfter is how long the check counts; 0 is until the next one.
	StaleAfter time.Duration `json:"-"`
}

// WorkersComponent sums up the build workers.
func WorkersComponent(workers []WorkerHealth) ComponentHealth {
	result := ComponentHealth{Name: ComponentWorkers, Label: "Build workers", State: ComponentOffline}
	reporting, ready, starting := 0, 0, 0
	for _, worker := range workers {
		if worker.LastSeenAt.After(result.CheckedAt) {
			result.CheckedAt = worker.LastSeenAt
		}
		if !worker.Reporting {
			continue
		}
		reporting++
		switch worker.Status {
		case WorkerStateReady:
			ready++
		case WorkerStateStarting:
			starting++
		case WorkerStateUnavailable:
			result.Detail = worker.Detail
		}
	}
	switch {
	case reporting == 0:
		result.Summary = "No build worker is running, so builds wait in the queue."
		return result
	case ready > 0:
		result.State = ComponentOnline
	case starting > 0:
		result.State = ComponentUnknown
	}
	result.Summary = fmt.Sprintf("%d of %d ready to take builds", ready, reporting)
	return result
}
