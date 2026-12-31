package cli

import (
	"fmt"
	"io"
	"sync"

	"app/internal/config"
	"app/internal/packagestore"
	"app/internal/web"
)

// noteLog writes a setting's note when it changes, so a control-repo value
// that was not used is reported once, not on every request.
type noteLog struct {
	out    io.Writer
	prefix string
	mu     sync.Mutex
	last   map[string]string
}

func (l *noteLog) report(name, note string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = make(map[string]string)
	}
	if l.last[name] == note {
		return
	}
	l.last[name] = note
	if note != "" {
		fmt.Fprintf(l.out, "%s Warning: %s\n", l.prefix, note)
	}
}

// narrowedPolicies applies the deployment's ceiling to the control repo's
// package conversion limit.
type narrowedPolicies struct {
	web.PackagePolicies
	cfg   config.Config
	notes *noteLog
}

func (p narrowedPolicies) ConversionLimit() (int, error) {
	requested, err := p.PackagePolicies.ConversionLimit()
	if err != nil {
		return 0, err
	}
	limit := p.cfg.EffectiveMaxConversions(requested, packagestore.DefaultConversions())
	p.notes.report(config.SettingMaxConversions, limit.Note)
	return limit.Value, nil
}

// narrowableSettings is what logEffectiveSettings needs from the control repo.
type narrowableSettings interface {
	ConversionLimit() (int, error)
	reliabilitySource
}

// logEffectiveSettings reports, at startup, the settings the control repo may
// narrow: their effective values, where each came from, and any control-repo
// value that was not used.
func logEffectiveSettings(out io.Writer, cfg config.Config, control narrowableSettings) error {
	requested := 0
	var reliability config.ReliabilityConfig
	if control != nil {
		var err error
		if requested, err = control.ConversionLimit(); err != nil {
			return err
		}
		if reliability, err = control.ReliabilitySettings(); err != nil {
			return err
		}
	}
	summary := cfg.EffectiveReliability(reliability)
	fmt.Fprintf(out, "[settings] reliability.enabled: %v (%s); reliability.retention_days: %s (%s)\n",
		summary.Enabled.Value, summary.Enabled.Source, config.ShowDays(summary.RetentionDays.Value), summary.RetentionDays.Source)
	for _, note := range summary.Notes() {
		fmt.Fprintf(out, "[settings] Warning: %s\n", note)
	}
	conversions := cfg.EffectiveMaxConversions(requested, packagestore.DefaultConversions())
	fmt.Fprintf(out, "[settings] %s: %d (%s)\n", config.SettingMaxConversions, conversions.Value, conversions.Source)
	if conversions.Note != "" {
		fmt.Fprintf(out, "[settings] Warning: %s\n", conversions.Note)
	}
	for _, name := range []string{config.SettingBaseRegistries, config.SettingImageProxy} {
		if cfg.Locked(name) {
			fmt.Fprintf(out, "[settings] %s: ignored (ignore_control_repo in config.yaml)\n", name)
		}
	}
	return nil
}
