package config

import (
	"fmt"
	"strconv"

	"gopkg.in/yaml.v3"
)

// Defaults for how long credential audit events are kept.
const (
	DefaultAuditChangeDays     = 365
	DefaultAuditResolveDays    = 30
	DefaultAuditMaxResolveRows = 100_000
)

// Limit is a positive number or the word "never". Zero and negative numbers
// are errors: keeping something forever must be said explicitly.
type Limit struct {
	N     int
	Never bool
	set   bool
}

// UnmarshalYAML accepts a positive integer or "never".
func (l *Limit) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: expected a positive number or \"never\"", node.Line)
	}
	if node.Value == "never" {
		*l = Limit{Never: true, set: true}
		return nil
	}
	n, err := strconv.Atoi(node.Value)
	if err != nil || n <= 0 {
		return fmt.Errorf("line %d: %q is not a positive number or \"never\"; a limit of zero or less is an error, use \"never\" to keep everything", node.Line, node.Value)
	}
	*l = Limit{N: n, set: true}
	return nil
}

// MarshalYAML writes the same forms UnmarshalYAML reads.
func (l Limit) MarshalYAML() (any, error) {
	if l.Never {
		return "never", nil
	}
	return l.N, nil
}

// IsZero lets omitempty drop an unset limit.
func (l Limit) IsZero() bool { return !l.set }

// resolve returns the limit with its default; 0 means never.
func (l Limit) resolve(def int) int {
	switch {
	case !l.set:
		return def
	case l.Never:
		return 0
	}
	return l.N
}

// CredentialAuditConfig sets credential audit retention. Change events
// (set, delete, key rotation, denials) and rollups are kept for ChangeDays;
// detailed routine resolves for ResolveDays, and at most MaxResolveRows of them.
type CredentialAuditConfig struct {
	ChangeDays     Limit `yaml:"change_days,omitempty"`
	ResolveDays    Limit `yaml:"resolve_days,omitempty"`
	MaxResolveRows Limit `yaml:"max_resolve_rows,omitempty"`
}

// AuditRetention is the effective retention; 0 means keep without limit.
type AuditRetention struct {
	ChangeDays, ResolveDays, MaxResolveRows int
}

// Retention returns the settings with defaults applied.
func (c CredentialAuditConfig) Retention() AuditRetention {
	return AuditRetention{
		ChangeDays:     c.ChangeDays.resolve(DefaultAuditChangeDays),
		ResolveDays:    c.ResolveDays.resolve(DefaultAuditResolveDays),
		MaxResolveRows: c.MaxResolveRows.resolve(DefaultAuditMaxResolveRows),
	}
}
