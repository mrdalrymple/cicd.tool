package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestActivityRetention(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"": 6 * time.Hour, "12h": 12 * time.Hour, "7d": 7 * 24 * time.Hour, "never": 0,
		"0h": -1, "-1d": -1, "7": -1, "90m": -1, "1.5h": -1, "d": -1, "999999d": -1, "99999999999h": -1,
	} {
		workspace := t.TempDir()
		if text != "" {
			if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("activity_retention: "+text+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := Load(workspace, "", nil)
		if want < 0 {
			if err == nil {
				t.Errorf("%q was accepted as %s", text, cfg.ActivityKept())
			}
			continue
		}
		if err != nil || cfg.ActivityKept() != want {
			t.Errorf("%q = %s, %v; want %s", text, cfg.ActivityKept(), err, want)
			continue
		}
		// Saving other settings keeps it.
		if err := Save(cfg); err != nil {
			t.Fatal(err)
		}
		if again, err := Load(workspace, "", nil); err != nil || again.ActivityKept() != want {
			t.Errorf("%q became %s when saved, %v", text, again.ActivityKept(), err)
		}
	}
}
