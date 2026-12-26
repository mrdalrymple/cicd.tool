package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func boolRef(value bool) *bool { return &value }

func TestReliabilityTheControlRepoCanOnlyNarrow(t *testing.T) {
	days := func(n int) Limit { return Limit{N: n, set: true} }
	never := Limit{Never: true, set: true}
	tests := []struct {
		name        string
		deployment  ReliabilityConfig
		control     ReliabilityConfig
		locked      bool
		wantEnabled bool
		wantDays    int
		wantSource  string
		wantNote    string
	}{
		{name: "defaults", wantEnabled: true, wantDays: 180, wantSource: SourceDefault},
		{name: "deployment sets days", deployment: ReliabilityConfig{RetentionDays: days(30)},
			wantEnabled: true, wantDays: 30, wantSource: SourceConfigFile},
		{name: "shorter control wins", control: ReliabilityConfig{RetentionDays: days(90)},
			wantEnabled: true, wantDays: 90, wantSource: SourceControlRepo},
		{name: "longer control is ignored", control: ReliabilityConfig{RetentionDays: days(365)},
			wantEnabled: true, wantDays: 180, wantSource: SourceDefault, wantNote: "wider than this deployment allows"},
		{name: "never in control is wider than any number", control: ReliabilityConfig{RetentionDays: never},
			wantEnabled: true, wantDays: 180, wantSource: SourceDefault, wantNote: "wider"},
		{name: "a number narrows a deployment that keeps forever",
			deployment: ReliabilityConfig{RetentionDays: never}, control: ReliabilityConfig{RetentionDays: days(10)},
			wantEnabled: true, wantDays: 10, wantSource: SourceControlRepo},
		{name: "control switches it off", control: ReliabilityConfig{Enabled: boolRef(false)},
			wantEnabled: false, wantDays: 180, wantSource: SourceDefault},
		{name: "control cannot switch it on", deployment: ReliabilityConfig{Enabled: boolRef(false)},
			control: ReliabilityConfig{Enabled: boolRef(true)}, wantEnabled: false, wantDays: 180,
			wantSource: SourceDefault, wantNote: "wider"},
		{name: "locked ignores even a narrower value", control: ReliabilityConfig{RetentionDays: days(7)},
			locked: true, wantEnabled: true, wantDays: 180, wantSource: SourceDefault, wantNote: "ignore_control_repo"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{Reliability: test.deployment}
			if test.locked {
				cfg.IgnoreControlRepo = []string{SettingReliability}
			}
			got := cfg.EffectiveReliability(test.control)
			if got.Enabled.Value != test.wantEnabled || got.RetentionDays.Value != test.wantDays {
				t.Fatalf("got enabled %v, %d days; want %v, %d", got.Enabled.Value, got.RetentionDays.Value, test.wantEnabled, test.wantDays)
			}
			if test.wantSource != "" && got.RetentionDays.Source != test.wantSource {
				t.Fatalf("retention source = %q, want %q", got.RetentionDays.Source, test.wantSource)
			}
			notes := strings.Join(got.Notes(), "\n")
			if (test.wantNote == "") != (notes == "") || !strings.Contains(notes, test.wantNote) {
				t.Fatalf("notes = %q, want one containing %q", notes, test.wantNote)
			}
		})
	}
}

func TestMaxConversionsTheDeploymentIsTheCeiling(t *testing.T) {
	cfg := Config{}
	if got := cfg.EffectiveMaxConversions(0, 2); got.Value != 2 || got.Source != SourceDefault {
		t.Fatalf("unset = %+v, want the server default", got)
	}
	if got := cfg.EffectiveMaxConversions(8, 2); got.Value != 2 || got.Note == "" {
		t.Fatalf("a control repo above the default = %+v, want the default and a note", got)
	}
	if got := cfg.EffectiveMaxConversions(1, 2); got.Value != 1 || got.Source != SourceControlRepo {
		t.Fatalf("a lower control repo value = %+v, want it used", got)
	}
	cfg.PackageStorage.MaxConversions = 8
	if got := cfg.EffectiveMaxConversions(6, 2); got.Value != 6 {
		t.Fatalf("under a raised ceiling = %+v, want 6", got)
	}
}

func TestIgnoreControlRepoNamesMustBeKnownAndAreSaved(t *testing.T) {
	workspace := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ignore_control_repo: [reliablity]\n")
	if _, err := Load(workspace, "", nil); err == nil || !strings.Contains(err.Error(), "reliablity") {
		t.Fatalf("Load() error = %v, want the unknown name", err)
	}
	write("ignore_control_repo: [reliability]\nreliability:\n  enabled: false\n  retention_days: 30\npackage_storage:\n  max_conversions: 3\n")
	cfg, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	again, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := again.EffectiveReliability(ReliabilityConfig{})
	if got.Enabled.Value || got.RetentionDays.Value != 30 || !again.Locked(SettingReliability) || again.PackageStorage.MaxConversions != 3 {
		t.Fatalf("after a save the settings were lost: %+v, locked %v, conversions %d",
			got, again.Locked(SettingReliability), again.PackageStorage.MaxConversions)
	}
}
