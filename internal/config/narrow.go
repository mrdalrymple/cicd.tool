package config

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Settings ownership: the deployment (flags, environment, config.yaml) owns
// the server's resources and how long data is kept. Where the control repo
// may also set such a setting, it can only narrow it, and the deployment can
// ignore the control repo for it with ignore_control_repo. Narrow is the one
// place that rule is applied.

// Where a setting's value came from.
const (
	SourceDefault     = "default"
	SourceConfigFile  = "config.yaml"
	SourceControlRepo = "control repo"
)

// Names of the settings the control repo may narrow, as ignore_control_repo
// spells them.
const (
	SettingReliability    = "reliability"
	SettingMaxConversions = "package_storage.max_conversions"
)

// Names of the settings only the control repo has, which a deployment that
// cannot reach what they name can ignore with ignore_control_repo.
const (
	SettingBaseRegistries = "images.base_registries"
	SettingImageProxy     = "images.proxy"
)

var ignorableSettings = []string{SettingReliability, SettingMaxConversions, SettingBaseRegistries, SettingImageProxy}

// Setting is a resolved value and where it came from.
type Setting[T any] struct {
	Value  T
	Source string
	// Note explains a control-repo value that was not used: wider than the
	// deployment's, or ignored because the deployment locked the setting.
	Note string
}

// Narrow applies the narrow-only rule to one setting. control is nil when the
// control repo does not set it. narrower reports whether a is narrower than b
// (keeps less, uses less, or is switched off); show formats a value for notes.
func Narrow[T comparable](name string, deployment Setting[T], control *T, locked bool,
	narrower func(a, b T) bool, show func(T) string) Setting[T] {
	if control == nil {
		return deployment
	}
	if locked {
		deployment.Note = fmt.Sprintf("%s: the control repo's %s is ignored because this deployment lists %s in ignore_control_repo; using %s (%s)",
			name, show(*control), name, show(deployment.Value), deployment.Source)
		return deployment
	}
	if narrower(*control, deployment.Value) {
		return Setting[T]{Value: *control, Source: SourceControlRepo}
	}
	if *control != deployment.Value {
		deployment.Note = fmt.Sprintf("%s: the control repo asks for %s, wider than this deployment allows; using %s (%s). The control repo may only narrow this setting",
			name, show(*control), show(deployment.Value), deployment.Source)
	}
	return deployment
}

// NarrowerDays compares retention periods, where 0 means kept forever.
func NarrowerDays(a, b int) bool { return a > 0 && (b == 0 || a < b) }

// NarrowerCount compares limits on how much of the server may be used.
func NarrowerCount(a, b int) bool { return a < b }

// NarrowerSwitch reports that a is off where b is on.
func NarrowerSwitch(a, b bool) bool { return !a && b }

// ShowDays formats a retention period, where 0 means kept forever.
func ShowDays(days int) string {
	if days == 0 {
		return "never (keep forever)"
	}
	return strconv.Itoa(days) + " days"
}

// ShowSwitch formats an on/off setting.
func ShowSwitch(on bool) string {
	if on {
		return "enabled"
	}
	return "disabled"
}

// Locked reports that the deployment ignores the control repo for a setting.
func (c Config) Locked(name string) bool { return slices.Contains(c.IgnoreControlRepo, name) }

func validateIgnoreControlRepo(names []string) error {
	for _, name := range names {
		if !slices.Contains(ignorableSettings, name) {
			return fmt.Errorf("ignore_control_repo: %q cannot be ignored; use one of %s",
				name, strings.Join(ignorableSettings, ", "))
		}
	}
	return nil
}

// limitDays returns a limit's days and source, with its default; 0 means never.
func limitDays(limit Limit, def int) Setting[int] {
	if limit.IsZero() {
		return Setting[int]{Value: def, Source: SourceDefault}
	}
	return Setting[int]{Value: limit.resolve(def), Source: SourceConfigFile}
}
