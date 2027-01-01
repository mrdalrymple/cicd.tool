package execution

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// This file is the read-only side of engine selection, used by diagnostics. It
// resolves contexts exactly as a build would, through the same code, but never
// starts an engine, holds a WSL distro, or changes anything.

// EngineInfo describes one Docker context and what answers behind it.
type EngineInfo struct {
	Name      string
	Host      string
	Current   bool   // the Docker CLI's current context
	Local     bool   // an engine on this machine, which is all the runner accepts
	Reachable bool   // answered an info request in time
	ServerOS  string // "linux" or "windows" when reachable
	Err       string // why it is not usable, when it is not
	// StoppedService is the stopped Windows service behind an engine that does
	// not answer, which only an administrator can start.
	StoppedService string
}

// Resolution is the engine a build for one container OS would use.
type Resolution struct {
	TargetOS string
	Engine   EngineInfo
	// Configured is true when the context was named in the configuration rather
	// than discovered by probing.
	Configured bool
	// Why says how it was chosen, such as "configured" or "your current context".
	Why string
	// Distro is the WSL distro that hosts the engine, when it is in one.
	Distro string
	// Desktop is true for Docker Desktop's Linux engine, which cannot run beside
	// its Windows engine.
	Desktop bool
	// StartedByBuild is true when no Linux engine runs, but a build would look
	// for a stopped one in the WSL distros and start it.
	StartedByBuild bool
	// Err is why no engine could be chosen, or why the chosen one cannot serve
	// this OS. Engine.Name is empty when nothing was chosen.
	Err string
}

// ClientVersion returns the Docker CLI's version line.
func (d *DockerCLI) ClientVersion(ctx context.Context) (string, error) {
	output, err := d.run(ctx, "--version")
	return strings.TrimSpace(string(output)), err
}

// InspectContexts lists every Docker context with its endpoint and, for engines
// on this machine, whether it answers and which container OS it serves.
func (d *DockerCLI) InspectContexts(ctx context.Context) ([]EngineInfo, error) {
	output, err := d.run(ctx, "context", "ls", "--format", "{{.Name}}")
	if err != nil {
		if executableMissing(err) {
			return nil, err
		}
		return nil, fmt.Errorf("list Docker contexts: %w", err)
	}
	current, _ := d.currentContext(ctx)
	names := strings.Fields(string(output))
	sort.Strings(names)
	infos := make([]EngineInfo, 0, len(names))
	for _, name := range names {
		infos = append(infos, d.inspectEngine(ctx, name, name == current))
	}
	return infos, nil
}

func (d *DockerCLI) inspectEngine(ctx context.Context, name string, current bool) EngineInfo {
	info := EngineInfo{Name: name, Current: current}
	engine, err := d.inspectContext(ctx, name)
	if err != nil {
		info.Err = err.Error()
		return info
	}
	info.Host = engine.host
	info.Local = isLocalDockerEndpoint(engine.host)
	if !info.Local {
		info.Err = "remote endpoint; the runner only supports engines on this machine"
		return info
	}
	probe, cancel := context.WithTimeout(ctx, dockerContextTimeout)
	defer cancel()
	serverOS, err := d.serverOS(probe, engine)
	if err != nil {
		info.Err = shortReason(err.Error(), engine.host)
		if service := d.stoppedDesktopService(ctx, engine); service != "" {
			info.StoppedService = service
			info.Err = fmt.Sprintf("its Windows service %q is stopped", service)
		}
		return info
	}
	info.Reachable, info.ServerOS = true, serverOS
	return info
}

// ResolveEngine reports which engine a build for targetOS would use, and whether
// it can serve that OS. It never starts an engine.
func (d *DockerCLI) ResolveEngine(ctx context.Context, targetOS string) Resolution {
	result := Resolution{TargetOS: targetOS, Configured: strings.TrimSpace(d.Contexts[targetOS]) != ""}
	engine, err := d.contextForPlatform(ctx, targetOS)
	if (err != nil || engine.why == "") && d.searchesWSL(targetOS) {
		if stopped, _ := d.stoppedTCPContexts(ctx); len(stopped) > 0 {
			result.Err = fmt.Sprintf("no running engine serves linux containers; a build would look in your WSL distros for the engine of context %q and start it", stopped[0].name)
			result.StartedByBuild = true
			return result
		}
	}
	if err != nil {
		result.Err = firstLine(err.Error())
		return result
	}
	result.Why = engine.why
	result.Engine = d.inspectEngine(ctx, engine.name, false)
	if result.Engine.Err != "" {
		result.Err = result.Engine.Err
		if !result.Configured {
			// With no context named for this OS, a build falls back to the current
			// context when nothing running matches, and tries to start that.
			result.Err = fmt.Sprintf("no running engine serves %s containers; a build would try to start the current context %q (%s)",
				targetOS, engine.name, result.Engine.Err)
		}
	} else if result.Engine.ServerOS != targetOS {
		result.Err = fmt.Sprintf("serves %s containers, not %s", result.Engine.ServerOS, targetOS)
	} else if targetOS == "linux" && d.hostOS() == "windows" {
		result.Distro = d.findDistro(ctx, engine, targetOS)
		if result.Distro == "" {
			_, result.Desktop, _ = d.engineIdentity(ctx, engine)
		}
	}
	return result
}

// shortReason turns a Docker CLI failure into one readable clause. The CLI's own
// text repeats the command line and the endpoint, which buries the cause.
func shortReason(text, host string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "actively refused"), strings.Contains(lower, "connection refused"):
		return "nothing is listening at " + host + " (the engine is not running)"
	case strings.Contains(lower, "cannot find the file specified"), strings.Contains(lower, "no such file or directory"),
		strings.Contains(lower, "file not found"):
		return "nothing answers at " + host + " (the engine is not running)"
	case strings.Contains(lower, "permission denied"), strings.Contains(lower, "access is denied"):
		return "permission denied at " + host + " (your user may lack access to the engine)"
	case strings.Contains(lower, "i/o timeout"), strings.Contains(lower, "deadline exceeded"):
		return "no answer from " + host + " in time"
	}
	line := firstLine(text)
	if i := strings.LastIndex(line, ": "); i >= 0 && len(line)-i < 160 {
		line = line[i+2:]
	}
	if len(line) > 160 {
		line = line[:157] + "..."
	}
	return line
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}
