package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// A Docker Engine inside a WSL distro is reached from Windows over loopback TCP,
// and nothing in its context says which distro that is. The runner has to know:
// the engine sees Windows paths under another name, and WSL stops an idle distro
// even while Docker runs in it.

// wslLookup is what looking for an engine's distro found.
type wslLookup struct {
	distro string
	// err is why it stayed unknown. It is nil when the engine needs no distro.
	err error
}

// engineDistro returns the WSL distro that hosts an engine, or "" when it runs
// elsewhere or its distro is not known. It looks at nothing, so it also works
// for an engine that is stopped.
func (d *DockerCLI) engineDistro(engine dockerEngineContext) string {
	if d.WSLDistro != "" && engine.name != "" && engine.name == d.Contexts["linux"] {
		return d.WSLDistro
	}
	d.distrosMu.Lock()
	defer d.distrosMu.Unlock()
	return d.distros[engine.host].distro
}

// findDistro is engineDistro for an engine that answers: when its distro is not
// known, it asks the running distros. It never starts one.
func (d *DockerCLI) findDistro(ctx context.Context, engine dockerEngineContext, serverOS string) string {
	if distro := d.engineDistro(engine); distro != "" {
		return distro
	}
	endpoint, err := url.Parse(engine.host)
	if err != nil || endpoint.Scheme != "tcp" || serverOS != "linux" || d.hostOS() != "windows" {
		return ""
	}
	d.distrosMu.Lock()
	defer d.distrosMu.Unlock()
	if known, ok := d.distros[engine.host]; ok {
		return known.distro
	}
	found := d.lookUpDistro(ctx, engine)
	if ctx.Err() != nil {
		return ""
	}
	if d.distros == nil {
		d.distros = make(map[string]wslLookup)
	}
	d.distros[engine.host] = found
	if found.distro != "" {
		d.notice(fmt.Sprintf("Docker context %q is the engine in WSL distro %q.", engine.name, found.distro))
	}
	return found.distro
}

// forgetUnknownDistro lets an engine that stopped be looked up again when it is
// back, because it may then be another one.
func (d *DockerCLI) forgetUnknownDistro(engine dockerEngineContext) {
	d.distrosMu.Lock()
	defer d.distrosMu.Unlock()
	if d.distros[engine.host].distro == "" {
		delete(d.distros, engine.host)
	}
}

func (d *DockerCLI) lookUpDistro(ctx context.Context, engine dockerEngineContext) wslLookup {
	id, desktop, err := d.engineIdentity(ctx, engine)
	if err != nil {
		return wslLookup{err: err}
	}
	if desktop {
		// Docker Desktop translates Windows paths itself.
		return wslLookup{}
	}
	names, err := d.wsl(ctx, "--list", "--running", "--quiet")
	if err == nil {
		for _, name := range strings.Split(names, "\n") {
			name = strings.TrimSpace(name)
			if name == "" || strings.HasPrefix(name, "docker-desktop") {
				continue
			}
			// All distros share one network, so only the socket says which engine
			// is the distro's own.
			theirs, err := d.wsl(ctx, "-d", name, "-u", "root", "--exec",
				"docker", "-H", "unix:///var/run/docker.sock", "info", "--format", "{{.ID}}")
			if err == nil && id != "" && strings.TrimSpace(theirs) == id {
				return wslLookup{distro: name}
			}
		}
		err = errors.New("no running WSL distro has this engine")
	}
	if d.WSLDistro != "" {
		return wslLookup{distro: d.WSLDistro}
	}
	return wslLookup{err: err}
}

// engineIdentity returns an engine's unique ID and whether it is Docker
// Desktop's Linux engine.
func (d *DockerCLI) engineIdentity(ctx context.Context, engine dockerEngineContext) (id string, desktop bool, err error) {
	probe, cancel := context.WithTimeout(ctx, dockerContextTimeout)
	defer cancel()
	output, err := d.runInContext(probe, engine.name, "info", "--format", "{{.ID}}|{{.OperatingSystem}}")
	if err != nil {
		return "", false, err
	}
	id, system, _ := strings.Cut(strings.TrimSpace(string(output)), "|")
	return id, system == "Docker Desktop", nil
}

// unknownDistroHint explains a mount that failed because the engine's distro is
// not known, or returns "".
func (d *DockerCLI) unknownDistroHint(engine dockerEngineContext) string {
	d.distrosMu.Lock()
	defer d.distrosMu.Unlock()
	found := d.distros[engine.host]
	if found.err == nil {
		return ""
	}
	return fmt.Sprintf("\nIf the engine of Docker context %q runs in a WSL distro, set `docker.wsl_distro` in the workspace config, so that Windows paths are translated for it (%v)",
		engine.name, found.err)
}

func (d *DockerCLI) wsl(ctx context.Context, args ...string) (string, error) {
	return d.wslWithin(ctx, dockerContextTimeout, args...)
}

func (d *DockerCLI) wslWithin(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if d.wslCommand != nil {
		return d.wslCommand(ctx, args...)
	}
	command := exec.CommandContext(ctx, "wsl.exe", args...)
	detachConsole(command)
	output, err := command.Output()
	// wsl.exe writes its own messages as UTF-16.
	output = bytes.ReplaceAll(output, []byte{0}, nil)
	if err != nil {
		return "", fmt.Errorf("wsl.exe %s: %w", strings.Join(args, " "), err)
	}
	return string(output), nil
}

func (d *DockerCLI) notice(message string) {
	if d.OnNotice != nil {
		d.OnNotice(message)
	}
}
