package config

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Kinds of data the maintenance job cleans up, as maintenance.external names
// them.
const (
	CleanupBuildHistory    = "build_history"
	CleanupCredentialAudit = "credential_audit"
	CleanupReliability     = "reliability"
	CleanupOperational     = "operational"
	CleanupActivity        = "activity"
	CleanupStageImages     = "stage_images"
)

var cleanupKinds = []string{CleanupBuildHistory, CleanupCredentialAudit, CleanupReliability, CleanupOperational, CleanupActivity, CleanupStageImages}

// DefaultMaintenanceInterval is how often the maintenance component cleans up.
const DefaultMaintenanceInterval = 24 * time.Hour

// MaintenanceConfig says how often data is cleaned up, and which kinds are
// cleaned up by something outside this application instead.
type MaintenanceConfig struct {
	// Interval is a Go duration such as 24h or 6h; empty takes the default.
	Interval string `yaml:"interval,omitempty"`
	// External names kinds of data this application must never delete,
	// because the organization cleans them up itself.
	External []string `yaml:"external,omitempty"`
}

// IsZero lets omitempty drop an empty section.
func (c MaintenanceConfig) IsZero() bool { return c.Interval == "" && len(c.External) == 0 }

// Every returns how often to clean up.
func (c MaintenanceConfig) Every() time.Duration {
	if c.Interval == "" {
		return DefaultMaintenanceInterval
	}
	every, _ := time.ParseDuration(c.Interval) // validated by Load
	return every
}

// IsExternal reports that a kind of data is cleaned up outside this
// application.
func (c MaintenanceConfig) IsExternal(kind string) bool { return slices.Contains(c.External, kind) }

func (c MaintenanceConfig) validate() error {
	if c.Interval != "" {
		every, err := time.ParseDuration(c.Interval)
		if err != nil || every < time.Minute {
			return fmt.Errorf("maintenance.interval %q must be a Go duration of at least 1m, such as 24h", c.Interval)
		}
	}
	for _, kind := range c.External {
		if !slices.Contains(cleanupKinds, kind) {
			return fmt.Errorf("maintenance.external: %q is not a kind of data that is cleaned up; use one of %s",
				kind, strings.Join(cleanupKinds, ", "))
		}
	}
	return nil
}
