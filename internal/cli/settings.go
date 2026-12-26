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

// conversionSettings is what logEffectiveSettings needs from the control repo.
type conversionSettings interface {
	ConversionLimit() (int, error)
}

// logEffectiveSettings reports, at startup, the settings the control repo may
// narrow: their effective values, where each came from, and any control-repo
// value that was not used.
func logEffectiveSettings(out io.Writer, cfg config.Config, control conversionSettings) error {
	requested := 0
	if control != nil {
		var err error
		if requested, err = control.ConversionLimit(); err != nil {
			return err
		}
	}
	conversions := cfg.EffectiveMaxConversions(requested, packagestore.DefaultConversions())
	fmt.Fprintf(out, "[settings] %s: %d (%s)\n", config.SettingMaxConversions, conversions.Value, conversions.Source)
	if conversions.Note != "" {
		fmt.Fprintf(out, "[settings] Warning: %s\n", conversions.Note)
	}
	return nil
}
