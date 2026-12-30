package cli

import (
	"testing"

	"app/internal/config"
	"app/internal/dockersetup"
)

func TestApplySetupResultSavesEngineAndContexts(t *testing.T) {
	cfg := config.Config{}
	ok := applySetupResult(&cfg, dockersetup.Result{
		Engine: config.EngineNative, Distro: "Ubuntu", LinuxContext: "linux-ctx", WindowsContext: "windows-ctx",
		Pending: "run the script", // a pending step must not stop the ready Linux half from being saved
	})
	if !ok || cfg.Docker.Engine != config.EngineNative || cfg.Docker.WSLDistro != "Ubuntu" ||
		cfg.Docker.Contexts["linux"] != "linux-ctx" || cfg.Docker.Contexts["windows"] != "windows-ctx" {
		t.Fatalf("ok = %v, docker = %+v", ok, cfg.Docker)
	}
}

func TestApplySetupResultDropsStaleWindowsContext(t *testing.T) {
	cfg := config.Config{Docker: config.DockerConfig{
		Contexts: map[string]string{"linux": "old", "windows": "desktop-windows"}, Engine: config.EngineDesktop, Services: map[string]string{"windows": "my-engine"},
	}}
	applySetupResult(&cfg, dockersetup.Result{Engine: config.EngineNative, LinuxContext: "linux-ctx"})
	if len(cfg.Docker.Services) != 0 {
		t.Fatalf("Services = %v; setup arranged its own engines, so service names for others must go", cfg.Docker.Services)
	}
	if _, found := cfg.Docker.Contexts["windows"]; found {
		t.Fatalf("contexts = %v; a --linux-only setup must not keep the old Windows engine", cfg.Docker.Contexts)
	}
}

func TestApplySetupResultKeepsTheServiceOfAKeptContext(t *testing.T) {
	cfg := config.Config{Docker: config.DockerConfig{
		Contexts: map[string]string{"linux": "mine"}, Services: map[string]string{"linux": "moby", "windows": "old"},
	}}
	applySetupResult(&cfg, dockersetup.Result{LinuxContext: "mine", KeptLinux: true, WindowsContext: "found"})
	if cfg.Docker.Services["linux"] != "moby" || cfg.Docker.Services["windows"] != "" {
		t.Fatalf("Services = %v, want only the kept context's", cfg.Docker.Services)
	}
}

func TestApplySetupResultLeavesConfigAloneOnLinuxHosts(t *testing.T) {
	cfg := config.Config{Docker: config.DockerConfig{Contexts: map[string]string{"linux": "mine"}}}
	if applySetupResult(&cfg, dockersetup.Result{}) || cfg.Docker.Contexts["linux"] != "mine" {
		t.Fatalf("a Linux host's empty result changed the config: %+v", cfg.Docker)
	}
}
