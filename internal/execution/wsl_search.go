package execution

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A stopped engine cannot say what it serves, so discovery never finds a Linux
// engine in a WSL distro that is off. Its Docker context still gives the port,
// and the distro's own Docker configuration says whether it listens there.

// wslBootTimeout bounds one look into a distro, which starts it when it is off.
const wslBootTimeout = 30 * time.Second

// WSLDistroInfo is one line of `wsl --list --verbose`.
type WSLDistroInfo struct {
	Name    string
	State   string // Running or Stopped
	Version string
	Default bool
}

// ParseWSLDistros reads the output of `wsl --list --verbose`.
func ParseWSLDistros(output string) []WSLDistroInfo {
	var distros []WSLDistroInfo
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		isDefault := strings.HasPrefix(line, "*")
		fields := strings.Fields(strings.TrimPrefix(line, "*"))
		if len(fields) != 3 || fields[0] == "NAME" {
			continue
		}
		distros = append(distros, WSLDistroInfo{Name: fields[0], State: fields[1], Version: fields[2], Default: isDefault})
	}
	return distros
}

// EngineDistros returns the distros that can host the user's Linux engine, the
// default one first. Docker Desktop's own and WSL 1 distros never can.
func EngineDistros(distros []WSLDistroInfo) []WSLDistroInfo {
	var candidates []WSLDistroInfo
	for _, distro := range distros {
		if !strings.HasPrefix(distro.Name, "docker-desktop") && distro.Version == "2" {
			candidates = append(candidates, distro)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Default && !candidates[j].Default })
	return candidates
}

// searchesWSL reports whether an engine for a container OS may be looked for in
// WSL distros: a Linux one, on Windows, that the settings leave open.
func (d *DockerCLI) searchesWSL(targetOS string) bool {
	return targetOS == "linux" && d.hostOS() == "windows" && strings.TrimSpace(d.Contexts["linux"]) == ""
}

// stoppedTCPContexts returns the contexts that point at a port of this machine
// where nothing answers. An engine in a WSL distro that is off looks like that.
func (d *DockerCLI) stoppedTCPContexts(ctx context.Context) ([]dockerEngineContext, error) {
	output, err := d.run(ctx, "context", "ls", "--format", "{{.Name}}")
	if err != nil {
		return nil, fmt.Errorf("list Docker contexts: %w", err)
	}
	names := strings.Fields(string(output))
	sort.Strings(names)
	var stopped []dockerEngineContext
	for _, name := range names {
		engine, err := d.inspectContext(ctx, name)
		if err != nil || enginePort(engine) == "" || !isLocalDockerEndpoint(engine.host) {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, dockerContextTimeout)
		_, err = d.serverOS(probe, engine)
		cancel()
		if err != nil {
			stopped = append(stopped, engine)
		}
	}
	return stopped, ctx.Err()
}

// enginePort returns the TCP port of an engine, or "" when it has none.
func enginePort(engine dockerEngineContext) string {
	endpoint, err := url.Parse(engine.host)
	if err != nil || endpoint.Scheme != "tcp" {
		return ""
	}
	if _, err := strconv.ParseUint(endpoint.Port(), 10, 16); err != nil {
		return ""
	}
	return endpoint.Port()
}

// findInWSL looks for the distro whose Docker is set up to listen on the port of
// a context that does not answer, and records it, so that startEngine can start
// that engine. Looking starts a distro that is off, so only a build that needs
// the engine may ask; WSL stops the others again by itself. found is false when
// there is none, and err then says where it looked, if it did. A search that
// found nothing is not repeated for a minute.
func (d *DockerCLI) findInWSL(ctx context.Context, targetOS string) (engine dockerEngineContext, found bool, err error) {
	if !d.searchesWSL(targetOS) {
		return dockerEngineContext{}, false, nil
	}
	d.searchMu.Lock()
	defer d.searchMu.Unlock()
	stopped, err := d.stoppedTCPContexts(ctx)
	if err != nil || len(stopped) == 0 {
		return dockerEngineContext{}, false, err
	}
	for _, engine := range stopped {
		if distro := d.engineDistro(engine); distro != "" {
			return inDistro(engine, distro), true, nil
		}
	}
	if d.searchErr != nil && d.timeNow().Sub(d.searchedAt) < dockerStartRetryAfter {
		return dockerEngineContext{}, false, d.searchErr
	}
	engine, distro, err := d.searchDistros(ctx, stopped)
	if ctx.Err() != nil {
		return dockerEngineContext{}, false, ctx.Err()
	}
	d.searchErr = err
	if err != nil {
		d.searchedAt = d.timeNow()
		return dockerEngineContext{}, false, err
	}
	d.distrosMu.Lock()
	if d.distros == nil {
		d.distros = make(map[string]wslLookup)
	}
	d.distros[engine.host] = wslLookup{distro: distro}
	d.distrosMu.Unlock()
	d.forgetStart(engine.host)
	d.notice(fmt.Sprintf("Docker context %q is the engine in WSL distro %q.", engine.name, distro))
	return inDistro(engine, distro), true, nil
}

// forgetStart drops a finished attempt to start the engine at host. It was made
// without knowing the distro, so it says nothing about the next one.
func (d *DockerCLI) forgetStart(host string) {
	d.startsMu.Lock()
	defer d.startsMu.Unlock()
	if attempt := d.starts[host]; attempt != nil {
		select {
		case <-attempt.done:
			delete(d.starts, host)
		default:
		}
	}
}

func inDistro(engine dockerEngineContext, distro string) dockerEngineContext {
	engine.os, engine.why = "linux", fmt.Sprintf("the engine in WSL distro %q", distro)
	return engine
}

func (d *DockerCLI) searchDistros(ctx context.Context, stopped []dockerEngineContext) (dockerEngineContext, string, error) {
	output, err := d.wsl(ctx, "--list", "--verbose")
	if err != nil {
		return dockerEngineContext{}, "", fmt.Errorf("look for the Linux engine in WSL: %w", err)
	}
	var looked []string
	for _, distro := range EngineDistros(ParseWSLDistros(output)) {
		if d.WSLDistro != "" && !strings.EqualFold(d.WSLDistro, distro.Name) {
			continue
		}
		for _, engine := range stopped {
			if d.listensInDistro(ctx, distro.Name, enginePort(engine)) {
				return engine, distro.Name, nil
			}
		}
		looked = append(looked, strconv.Quote(distro.Name))
	}
	if len(looked) == 0 {
		return dockerEngineContext{}, "", errors.New("no WSL 2 distro was found that could host the Linux engine")
	}
	var wanted []string
	for _, engine := range stopped {
		wanted = append(wanted, fmt.Sprintf("%q (port %s)", engine.name, enginePort(engine)))
	}
	return dockerEngineContext{}, "", fmt.Errorf("looked in WSL distro %s, but Docker is not set up there to listen for context %s",
		strings.Join(looked, ", "), strings.Join(wanted, ", "))
}

// listensInDistro reads the distro's Docker configuration. Asking which ports
// are open would not do: all distros share one network, and its Docker may
// still be starting.
func (d *DockerCLI) listensInDistro(ctx context.Context, distro, port string) bool {
	unit := strings.TrimSuffix(d.serviceFor("linux", "docker"), ".service") + ".service"
	_, err := d.wslWithin(ctx, wslBootTimeout, "-d", distro, "-u", "root", "--exec",
		"grep", "-rqsE", "^[^#]*tcp://[^:/]*:"+port+"([^0-9]|$)",
		"/etc/docker/daemon.json", "/etc/default/docker",
		"/etc/systemd/system/"+unit, "/etc/systemd/system/"+unit+".d",
		"/usr/lib/systemd/system/"+unit, "/lib/systemd/system/"+unit)
	return err == nil
}

// tellDistro reports the distro of an engine that builds use, once.
func (d *DockerCLI) tellDistro(engine dockerEngineContext, distro string) {
	if d.OnDistroFound == nil || distro == "" || engine.name == d.Contexts["linux"] {
		return
	}
	d.distrosMu.Lock()
	told := d.distrosTold[engine.host]
	if d.distrosTold == nil {
		d.distrosTold = make(map[string]bool)
	}
	d.distrosTold[engine.host] = true
	d.distrosMu.Unlock()
	if !told {
		d.OnDistroFound(engine.name, distro)
	}
}
