package dockersetup

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"app/internal/config"
	"app/internal/execution"
	"app/internal/product"
)

// Engines is what Diagnose needs from the runner's engine selection. Both
// methods are read-only; *execution.DockerCLI implements it.
type Engines interface {
	ClientVersion(ctx context.Context) (string, error)
	InspectContexts(ctx context.Context) ([]execution.EngineInfo, error)
	ResolveEngine(ctx context.Context, targetOS string) execution.Resolution
}

// DiagnoseOptions describes the machine and configuration to report on.
type DiagnoseOptions struct {
	Workspace   string
	Config      config.Config // zero when no workspace was given
	ConfigError string        // why the configuration could not be loaded, if it could not
	Engines     Engines
	Runner      Runner
	Port        int // loopback port setup uses for the WSL engine
	Out         io.Writer

	GOOS, GOARCH      string
	LookPath          func(string) (string, error)
	Stat              func(string) (os.FileInfo, error)
	Getenv            func(string) string
	DesktopExecutable func() string
}

// Section is one titled block of the report.
type Section struct {
	Title string
	Lines []string
}

// Verdict is the outcome for one container OS.
type Verdict struct {
	OS       string
	Expected bool // this host and configuration are meant to build this OS
	Ready    bool
	Summary  string
	Fix      string // what to run next, when not ready
}

// Report is the result of Diagnose.
type Report struct {
	Sections []Section
	Verdicts []Verdict
}

// Ready is true when every container OS this host is expected to build can be
// served right now. An OS that is not expected, such as Windows containers on a
// Linux host, does not count against it.
func (r Report) Ready() bool {
	for _, verdict := range r.Verdicts {
		if verdict.Expected && !verdict.Ready {
			return false
		}
	}
	return true
}

// Write prints the report as text.
func (r Report) Write(w io.Writer) {
	for _, section := range r.Sections {
		fmt.Fprintf(w, "%s\n", section.Title)
		for _, line := range section.Lines {
			fmt.Fprintf(w, "  %s\n", line)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "Verdict")
	for _, verdict := range r.Verdicts {
		state := "ready"
		switch {
		case !verdict.Expected && !verdict.Ready:
			state = "not available"
		case !verdict.Ready:
			state = "NOT READY"
		}
		fmt.Fprintf(w, "  %-8s %s: %s\n", verdict.OS, state, verdict.Summary)
		if verdict.Fix != "" {
			fmt.Fprintf(w, "           fix: %s\n", strings.ReplaceAll(verdict.Fix, "\n", "\n                "))
		}
	}
}

type diagnosis struct {
	DiagnoseOptions
	report Report
	// desktopLinux is true when Linux stages use Docker Desktop, which then
	// cannot run Windows containers.
	desktopLinux bool
}

// Diagnose reports what is installed and what the runner would choose. It only
// reads: it never starts, installs, configures or switches anything, and it does
// not start a stopped WSL distro just to look inside it.
func Diagnose(ctx context.Context, options DiagnoseOptions) Report {
	d := diagnosis{DiagnoseOptions: options}
	if d.GOOS == "" {
		d.GOOS = runtime.GOOS
	}
	if d.GOARCH == "" {
		d.GOARCH = runtime.GOARCH
	}
	if d.Port == 0 {
		d.Port = DefaultPort
	}
	if d.LookPath == nil {
		d.LookPath = exec.LookPath
	}
	if d.Stat == nil {
		d.Stat = os.Stat
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	if d.DesktopExecutable == nil {
		d.DesktopExecutable = execution.DockerDesktopExecutable
	}

	d.host()
	d.settings()
	d.client(ctx)
	var native nativeState
	var wsl wslState
	switch d.GOOS {
	case "windows":
		d.desktop()
		native = d.nativeEngine(ctx)
		wsl = d.wslEngine(ctx)
	case "linux":
		d.linuxEngine(ctx)
	}
	d.contexts(ctx)
	d.verdicts(ctx, native, wsl)
	return d.report
}

func (d *diagnosis) add(title string, lines ...string) {
	d.report.Sections = append(d.report.Sections, Section{Title: title, Lines: lines})
}

func (d *diagnosis) host() {
	var can string
	switch d.GOOS {
	case "windows":
		can = "Linux and Windows containers, at the same time, on separate engines"
	case "linux":
		can = "Linux containers only; Windows stages need a Windows host"
	default:
		can = "not supported by this tool's setup; use Docker Desktop and the default Docker context"
	}
	d.add("Host", fmt.Sprintf("%s/%s", d.GOOS, d.GOARCH), "can build: "+can)
}

func (d *diagnosis) settings() {
	if d.Workspace == "" {
		d.add("Settings", "no workspace given (-w, or "+product.EnvWorkspace+"), so no saved configuration was read")
		return
	}
	lines := []string{"workspace: " + d.Workspace}
	if d.ConfigError != "" {
		lines = append(lines, "config error: "+d.ConfigError)
		d.add("Settings", lines...)
		return
	}
	cfg := d.Config
	backend := cfg.ExecutionBackend
	if backend == "" {
		backend = config.ExecutionDocker + " (default)"
	}
	lines = append(lines, "execution_backend: "+backend)
	lines = append(lines, "docker.engine: "+orNone(cfg.Docker.Engine))
	lines = append(lines, "docker.contexts: "+formatMap(cfg.Docker.Contexts)+" (the environment can override these)")
	lines = append(lines, "docker.wsl_distro: "+orNone(cfg.Docker.WSLDistro))
	lines = append(lines, "docker.services: "+formatMap(cfg.Docker.Services))
	d.add("Settings", lines...)
}

func (d *diagnosis) client(ctx context.Context) {
	var lines []string
	if path, err := d.LookPath("docker"); err == nil {
		lines = append(lines, "docker on PATH: "+path)
	} else {
		lines = append(lines, "docker on PATH: not found")
	}
	if d.GOOS == "windows" {
		if programFiles := d.Getenv("ProgramFiles"); programFiles != "" {
			installed := filepath.Join(programFiles, "Docker", "docker.exe")
			if _, err := d.Stat(installed); err == nil {
				lines = append(lines, "installed by "+windowsScript+": "+installed)
			}
		}
	}
	if d.Engines != nil {
		if version, err := d.Engines.ClientVersion(ctx); err == nil {
			lines = append(lines, "version: "+version)
		} else {
			lines = append(lines, "version: unavailable ("+firstLine(err.Error())+")")
		}
	}
	d.add("Docker command line", lines...)
}

func (d *diagnosis) desktop() {
	exe := d.DesktopExecutable()
	if exe == "" {
		d.add("Docker Desktop", "not installed")
		return
	}
	scope := "all users"
	if local := d.Getenv("LOCALAPPDATA"); local != "" && strings.HasPrefix(strings.ToLower(exe), strings.ToLower(local)) {
		scope = "this user only"
	}
	lines := []string{"installed: " + exe + " (" + scope + ")"}
	cli := filepath.Join(filepath.Dir(exe), "DockerCli.exe")
	if _, err := d.Stat(cli); err == nil {
		lines = append(lines, "mode switch tool: "+cli)
	} else {
		lines = append(lines, "mode switch tool: DockerCli.exe not found beside it, so setup cannot switch it to Windows containers")
	}
	d.add("Docker Desktop", lines...)
}

type nativeState struct {
	Installed bool
	Running   bool
}

// serviceState asks Windows about a service. Only a missing service counts as
// "not installed"; any other failure is reported as unknown.
func (d *diagnosis) serviceState(ctx context.Context, name string) (state string, installed, running bool) {
	output, err := d.Runner.Run(ctx, "", "sc.exe", "query", name)
	if err != nil {
		if strings.Contains(err.Error(), "1060") {
			return "not installed", false, false
		}
		return "could not be queried: " + firstLine(err.Error()), false, false
	}
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[0] == "STATE" {
			state = strings.ToLower(fields[3])
			return state, true, state == "running"
		}
	}
	return "installed (state unknown)", true, false
}

func (d *diagnosis) nativeEngine(ctx context.Context) nativeState {
	if d.Runner == nil {
		return nativeState{}
	}
	state, installed, running := d.serviceState(ctx, product.DockerService)
	lines := []string{fmt.Sprintf("service %q: %s", product.DockerService, state)}
	lines = append(lines, "named pipe: "+nativePipe, "installed by: "+windowsScript+" (run as Administrator)")
	if custom := d.Config.Docker.Services["windows"]; custom != "" {
		customState, _, _ := d.serviceState(ctx, custom)
		lines = append(lines, fmt.Sprintf("configured service %q: %s", custom, customState))
	}
	d.add("Native Windows engine (without Docker Desktop)", lines...)
	return nativeState{Installed: installed, Running: running}
}

type wslState struct {
	Available bool
	Distro    string
	Running   bool
	Facts     probe // nil unless the distro was running and could be read
}

func (d *diagnosis) wslEngine(ctx context.Context) wslState {
	if d.Runner == nil {
		return wslState{}
	}
	output, err := d.Runner.Run(ctx, "", "wsl.exe", "--list", "--verbose")
	if err != nil {
		d.add("WSL (Linux engine)", "not available: "+firstLine(err.Error()), "fix: run `wsl --install` in an Administrator terminal, or "+windowsScript)
		return wslState{}
	}
	distros := execution.ParseWSLDistros(string(output))
	state := wslState{Available: true}
	var lines []string
	for _, distro := range distros {
		note := ""
		switch {
		case strings.HasPrefix(distro.Name, "docker-desktop"):
			note = " (Docker Desktop's own; never used)"
		case distro.Version != "2":
			note = " (WSL 1; not usable)"
		}
		mark := " "
		if distro.Default {
			mark = "*"
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s, WSL %s%s", mark, distro.Name, strings.ToLower(distro.State), distro.Version, note))
	}
	if len(distros) == 0 {
		lines = append(lines, "no distros installed; install one with `wsl --install -d Ubuntu`")
	}
	chosen, err := pickDistro(distros, d.Config.Docker.WSLDistro)
	if err != nil {
		lines = append(lines, "engine distro: "+err.Error())
		d.add("WSL (Linux engine)", lines...)
		return state
	}
	state.Distro = chosen.Name
	which := "the distro setup would choose"
	if d.Config.Docker.WSLDistro != "" {
		which = "the configured distro"
	}
	lines = append(lines, fmt.Sprintf("engine distro: %s (%s)", chosen.Name, which))
	if !strings.EqualFold(chosen.State, "running") {
		lines = append(lines, "not read: it is stopped, and looking inside would start it")
		d.add("WSL (Linux engine)", lines...)
		return state
	}
	state.Running = true
	facts, err := probeDistro(ctx, d.Runner, chosen.Name, d.Port)
	if err != nil {
		lines = append(lines, "could not read it: "+firstLine(err.Error()))
		d.add("WSL (Linux engine)", lines...)
		return state
	}
	state.Facts = facts
	hosts := facts["daemon_hosts"]
	if facts.hostsConflict() {
		hosts += " (conflict: the engine is not listening where setup needs it)"
	}
	lines = append(lines,
		"systemd running: "+facts["systemd"],
		"docker command: "+facts["docker"],
		"Docker Desktop integration on this distro: "+facts["desktop_integration"],
		"daemon.json sets \"hosts\": "+hosts,
		fmt.Sprintf("engine listening on 127.0.0.1:%d: %s", d.Port, facts["listening"]),
	)
	d.add("WSL (Linux engine)", lines...)
	return state
}

func (d *diagnosis) linuxEngine(ctx context.Context) {
	var lines []string
	statLine := func(label, path string) bool {
		info, err := d.Stat(path)
		if err != nil {
			lines = append(lines, fmt.Sprintf("%s: %s not present", label, path))
			return false
		}
		lines = append(lines, fmt.Sprintf("%s: %s (%s)", label, path, info.Mode()))
		return true
	}
	statLine("system socket", "/var/run/docker.sock")
	if runtimeDir := d.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		statLine("rootless socket", filepath.Join(runtimeDir, "docker.sock"))
	}
	if d.Runner != nil {
		if groups, err := d.Runner.Run(ctx, "", "id", "-nG"); err == nil {
			in := "no"
			for _, group := range strings.Fields(string(groups)) {
				if group == "docker" {
					in = "yes"
				}
			}
			lines = append(lines, "this user is in the docker group: "+in)
		}
		name := "docker"
		if custom := d.Config.Docker.Services["linux"]; custom != "" {
			name = custom
		}
		active, _ := d.Runner.Run(ctx, "", "systemctl", "is-active", name)
		status := strings.TrimSpace(string(active))
		if status == "" {
			status = "unknown (systemctl unavailable or no such unit)"
		}
		lines = append(lines, fmt.Sprintf("systemd unit %q: %s", name, status))
	}
	d.add("Linux engine", lines...)
}

func (d *diagnosis) contexts(ctx context.Context) {
	if d.Engines == nil {
		return
	}
	infos, err := d.Engines.InspectContexts(ctx)
	if err != nil {
		d.add("Docker contexts", "could not list them: "+firstLine(err.Error()))
		return
	}
	if len(infos) == 0 {
		d.add("Docker contexts", "none")
		return
	}
	sort.SliceStable(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	var lines []string
	for _, info := range infos {
		mark := " "
		if info.Current {
			mark = "*"
		}
		status := "serves " + info.ServerOS + " containers"
		if !info.Reachable {
			status = "not usable: " + info.Err
		}
		lines = append(lines, fmt.Sprintf("%s %s  %s  %s", mark, info.Name, info.Host, status))
	}
	lines = append(lines, "(* is the Docker CLI's current context; the runner never changes it)")
	d.add("Docker contexts", lines...)
}

func (d *diagnosis) verdicts(ctx context.Context, native nativeState, wsl wslState) {
	engine := "docker.engine unset"
	if d.Config.Docker.Engine != "" {
		engine = "docker.engine is " + d.Config.Docker.Engine
	}
	if d.GOOS == "windows" {
		desktop := d.DesktopExecutable() != ""
		pick := "neither the native engine nor Docker Desktop is installed, so `setup docker` would print the native install command"
		switch {
		case native.Installed:
			pick = "the native engine (installed, so it wins over Docker Desktop)"
		case desktop:
			pick = "Docker Desktop (installed; the native engine is not)"
		}
		d.add("What `setup docker --engine auto` would choose", pick+"; "+engine)
	}

	linux := d.verdict(ctx, "linux", true, native, wsl)
	windowsExpected := d.GOOS == "windows" && (d.Config.Docker.Contexts["windows"] != "" || native.Installed || d.DesktopExecutable() != "")
	if d.linuxOnlyByChoice() || (d.desktopLinux && d.Config.Docker.Contexts["windows"] == "" && !native.Installed) {
		windowsExpected = false
	}
	windows := d.verdict(ctx, "windows", windowsExpected, native, wsl)
	d.report.Verdicts = []Verdict{linux, windows}
}

// linuxOnlyByChoice is true when a workspace's saved settings configure a Linux
// engine and deliberately no Windows one, which is what `setup docker
// --linux-only` leaves. Windows containers are then not expected, even if
// Docker Desktop happens to be installed.
func (d *diagnosis) linuxOnlyByChoice() bool {
	return d.Workspace != "" && d.ConfigError == "" &&
		d.Config.Docker.Contexts["linux"] != "" && d.Config.Docker.Contexts["windows"] == ""
}

func (d *diagnosis) verdict(ctx context.Context, targetOS string, expected bool, native nativeState, wsl wslState) Verdict {
	verdict := Verdict{OS: targetOS, Expected: expected}
	if d.Engines == nil {
		verdict.Summary = "not checked (no Docker command line)"
		return verdict
	}
	if targetOS == "windows" && d.GOOS != "windows" && d.Config.Docker.Contexts["windows"] == "" {
		verdict.Summary = "this host cannot run Windows containers; run Windows stages on a Windows host"
		return verdict
	}
	resolution := d.Engines.ResolveEngine(ctx, targetOS)
	if resolution.Err == "" {
		d.desktopLinux = d.desktopLinux || resolution.Desktop
		verdict.Ready = true
		verdict.Summary = fmt.Sprintf("context %q (%s) at %s serves %s containers", resolution.Engine.Name, resolution.Why, resolution.Engine.Host, targetOS)
		if resolution.Distro != "" {
			verdict.Summary += fmt.Sprintf(", from WSL distro %q", resolution.Distro)
		}
		return verdict
	}
	verdict.Summary = resolution.Err
	if resolution.Configured && resolution.Engine.Name != "" {
		verdict.Summary = fmt.Sprintf("configured context %q: %s", resolution.Engine.Name, resolution.Err)
	}
	if !expected {
		verdict.Summary += " (not set up; optional on this host)"
		verdict.Fix = d.windowsFix(native)
		return verdict
	}
	if targetOS == "linux" {
		verdict.Fix = d.linuxFix(wsl)
	} else {
		verdict.Fix = d.windowsFix(native)
	}
	if resolution.StartedByBuild {
		verdict.Fix = "nothing to do if that engine is set up: the first build that needs it starts it. Otherwise: " + verdict.Fix
	}
	if service := resolution.Engine.StoppedService; targetOS == "windows" && service != "" {
		verdict.Fix = "in an Administrator terminal, run `sc.exe start " + service + "`; if it does not start, restart Docker Desktop"
		return verdict
	}
	// An engine that is set up but simply stopped is started by the runner when a
	// build needs it, so say that instead of sending the user back through setup.
	if resolution.Configured && strings.Contains(resolution.Err, "not running") {
		if start := d.startNow(targetOS, native, wsl); start != "" {
			verdict.Fix = "this engine is set up but stopped. A build starts it itself when it needs it; to start it now: " + start
		}
	}
	return verdict
}

// startNow is the command that starts an engine that is already set up.
func (d *diagnosis) startNow(targetOS string, native nativeState, wsl wslState) string {
	switch {
	case d.GOOS == "linux":
		name := "docker"
		if custom := d.Config.Docker.Services["linux"]; custom != "" {
			name = custom
		}
		return "sudo systemctl start " + name
	case targetOS == "linux" && wsl.Distro != "":
		name := "docker"
		if custom := d.Config.Docker.Services["linux"]; custom != "" {
			name = custom
		}
		return "wsl -d " + wsl.Distro + " -u root -- systemctl start " + name
	case targetOS == "windows" && native.Installed:
		name := product.DockerService
		if custom := d.Config.Docker.Services["windows"]; custom != "" {
			name = custom
		}
		return "in an Administrator terminal, sc.exe start " + name
	case targetOS == "windows" && d.DesktopExecutable() != "":
		return "docker desktop start, then switch it to Windows containers"
	}
	return ""
}

func (d *diagnosis) linuxFix(wsl wslState) string {
	if d.GOOS != "windows" {
		return "run scripts/setup-docker.sh (installs, starts and gives your user access), then `" + product.Name + " status agent` again"
	}
	switch {
	case !wsl.Available:
		return "WSL is missing: run `wsl --install` in an Administrator terminal, then `" + product.Name + " setup docker`"
	case wsl.Distro == "":
		return "install a WSL 2 distro with `wsl --install -d Ubuntu`, then run `" + product.Name + " setup docker`"
	case wsl.Facts != nil && (wsl.Facts["desktop_integration"] == "yes" || wsl.Facts.hostsConflict()):
		return "the distro has a configuration conflict (see the WSL section); `" + product.Name + " setup docker` explains how to resolve it"
	default:
		return "run `" + product.Name + " setup docker`"
	}
}

func (d *diagnosis) windowsFix(native nativeState) string {
	switch {
	case native.Installed && !native.Running:
		return "the native engine is installed but stopped: in an Administrator terminal run `sc.exe start " + product.DockerService + "`"
	case d.desktopLinux:
		return "Docker Desktop runs your Linux containers and cannot run Windows ones at the same time; `" + product.Name + " setup docker` explains how to add a second engine"
	case d.DesktopExecutable() != "":
		return "start Docker Desktop and switch it to Windows containers, or run `" + product.Name + " setup docker`"
	default:
		return "in an Administrator PowerShell, from the source checkout, run:\n" +
			"powershell -ExecutionPolicy Bypass -File " + windowsScript + "\n" +
			"then `" + product.Name + " setup docker`"
	}
}

func orNone(value string) string {
	if value == "" {
		return "(not set)"
	}
	return value
}

func formatMap(values map[string]string) string {
	if len(values) == 0 {
		return "(not set)"
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+values[key])
	}
	return strings.Join(parts, ", ")
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}
