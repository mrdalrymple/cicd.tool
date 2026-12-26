package config

import "fmt"

// DefaultReliabilityRetentionDays is how long the reliability summary keeps a
// day's counts when nothing says otherwise.
const DefaultReliabilityRetentionDays = 180

// ReliabilityConfig switches the reliability summary (daily counts of how
// stages, steps and failures went) and says how long it is kept. The same
// shape is read from config.yaml and from the control repo, which may only
// narrow the deployment's values.
type ReliabilityConfig struct {
	Enabled       *bool `yaml:"enabled,omitempty"`
	RetentionDays Limit `yaml:"retention_days,omitempty"`
}

// IsZero lets omitempty drop an empty section.
func (c ReliabilityConfig) IsZero() bool { return c.Enabled == nil && c.RetentionDays.IsZero() }

// ReliabilitySettings are the effective reliability settings.
type ReliabilitySettings struct {
	Enabled Setting[bool]
	// RetentionDays is 0 when days are kept forever.
	RetentionDays Setting[int]
}

// Notes are the explanations of control-repo values that were not used.
func (s ReliabilitySettings) Notes() []string {
	var notes []string
	for _, note := range []string{s.Enabled.Note, s.RetentionDays.Note} {
		if note != "" {
			notes = append(notes, note)
		}
	}
	return notes
}

// EffectiveReliability combines the deployment's reliability settings with
// the control repo's, which can only narrow them.
func (c Config) EffectiveReliability(control ReliabilityConfig) ReliabilitySettings {
	enabled := Setting[bool]{Value: true, Source: SourceDefault}
	if c.Reliability.Enabled != nil {
		enabled = Setting[bool]{Value: *c.Reliability.Enabled, Source: SourceConfigFile}
	}
	days := limitDays(c.Reliability.RetentionDays, DefaultReliabilityRetentionDays)
	locked := c.Locked(SettingReliability)
	var controlDays *int
	if !control.RetentionDays.IsZero() {
		value := control.RetentionDays.resolve(DefaultReliabilityRetentionDays)
		controlDays = &value
	}
	return ReliabilitySettings{
		Enabled:       Narrow(SettingReliability+".enabled", enabled, control.Enabled, locked, NarrowerSwitch, ShowSwitch),
		RetentionDays: Narrow(SettingReliability+".retention_days", days, controlDays, locked, NarrowerDays, ShowDays),
	}
}

// PackageStorageConfig holds the deployment's limits on package storage work.
type PackageStorageConfig struct {
	// MaxConversions is how many downloads this server compresses at once, and
	// the most the control repo may ask for; 0 takes the default, a quarter of
	// the server's cores.
	MaxConversions int `yaml:"max_conversions,omitempty"`
}

// EffectiveMaxConversions combines the deployment's conversion limit with the
// control repo's (0 when it does not set one), which can only lower it.
// defaultLimit is the server's default.
func (c Config) EffectiveMaxConversions(control, defaultLimit int) Setting[int] {
	deployment := Setting[int]{Value: defaultLimit, Source: SourceDefault}
	if c.PackageStorage.MaxConversions > 0 {
		deployment = Setting[int]{Value: c.PackageStorage.MaxConversions, Source: SourceConfigFile}
	}
	var requested *int
	if control > 0 {
		requested = &control
	}
	return Narrow(SettingMaxConversions, deployment, requested, c.Locked(SettingMaxConversions),
		NarrowerCount, func(n int) string { return fmt.Sprintf("%d at once", n) })
}
