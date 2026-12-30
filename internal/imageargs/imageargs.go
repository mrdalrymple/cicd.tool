// Package imageargs decides which Docker build arguments the control repo's
// settings give to an image. A Dockerfile opts in by declaring an argument with
// ARG; one that does not declare it is built as before. Only the proxy is given
// to every build, because Docker knows its arguments without an ARG.
package imageargs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Settings are the arguments the control repo offers to every image build.
type Settings struct {
	// Registries say where base images are pulled from. They are given to
	// arguments declared before the first FROM and are not part of an image's
	// identity: another address for the same images rebuilds nothing.
	Registries map[string]string
	// Args may change what is in an image, so they are part of its identity.
	Args map[string]string
	// Proxy holds the proxy variables. Like Registries they only say how things
	// are downloaded, so they are not part of an image's identity.
	Proxy map[string]string
}

// Proxy is how image builds reach the network.
type Proxy struct {
	HTTP    string   `yaml:"http,omitempty"`
	HTTPS   string   `yaml:"https,omitempty"`
	NoProxy []string `yaml:"no_proxy,omitempty"`
}

var (
	validName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// A registry host has a dot or a port, or is localhost; Docker reads
	// anything else as a path on Docker Hub.
	validRegistry = regexp.MustCompile(`^(localhost|[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+|[A-Za-z0-9.-]+:[0-9]+)(:[0-9]+)?(/[a-z0-9._-]+)*/?$`)
)

// New checks the settings and ends each registry with a slash, so that a
// Dockerfile can put the argument directly before an image name.
func New(registries, args map[string]string) (Settings, error) {
	settings := Settings{Registries: make(map[string]string, len(registries)), Args: args}
	for _, name := range slices.Sorted(maps.Keys(registries)) {
		value := registries[name]
		if !validName.MatchString(name) {
			return Settings{}, fmt.Errorf("images.base_registries: %q is not a valid argument name; use letters, digits and _", name)
		}
		if _, both := args[name]; both {
			return Settings{}, fmt.Errorf("%s is in both images.base_registries and images.build_args; keep one, because only build_args rebuild images when they change", name)
		}
		if strings.Contains(value, "://") {
			return Settings{}, fmt.Errorf("images.base_registries.%s: write %q without https://, because an image name cannot have it", name, value)
		}
		if !validRegistry.MatchString(value) {
			return Settings{}, fmt.Errorf("images.base_registries.%s: %q is not a registry address such as registry.example.com/docker-hub", name, value)
		}
		settings.Registries[name] = strings.TrimSuffix(value, "/") + "/"
	}
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if !validName.MatchString(name) {
			return Settings{}, fmt.Errorf("images.build_args: %q is not a valid argument name; use letters, digits and _", name)
		}
		if strings.ContainsAny(args[name], "\x00\r\n") {
			return Settings{}, fmt.Errorf("images.build_args.%s must be a single line", name)
		}
	}
	return settings, nil
}

// WithProxy checks a proxy and adds it to the settings. Each variable is set in
// upper and lower case, because programs differ in which one they read. Errors
// leave the address out, since it may hold a password.
func (s Settings) WithProxy(proxy Proxy) (Settings, error) {
	variables := map[string]string{}
	set := func(name, value string) {
		variables[name], variables[strings.ToLower(name)] = value, value
	}
	for _, address := range []struct{ key, name, value string }{
		{"http", "HTTP_PROXY", proxy.HTTP}, {"https", "HTTPS_PROXY", proxy.HTTPS},
	} {
		if address.value == "" {
			continue
		}
		parsed, err := url.Parse(address.value)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
			return Settings{}, fmt.Errorf("images.proxy.%s is not a proxy address such as http://proxy.example.com:3128", address.key)
		}
		if parsed.User != nil {
			return Settings{}, fmt.Errorf("images.proxy.%s has a user name or password; remove it, because the control repo and build logs must not hold secrets", address.key)
		}
		set(address.name, address.value)
	}
	for _, host := range proxy.NoProxy {
		if host == "" || strings.ContainsAny(host, ", \t\x00\r\n") {
			return Settings{}, fmt.Errorf("images.proxy.no_proxy: %q is not one host, domain or address", host)
		}
	}
	if len(proxy.NoProxy) > 0 {
		set("NO_PROXY", strings.Join(proxy.NoProxy, ","))
	}
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		_, registry := s.Registries[name]
		if _, arg := s.Args[name]; arg || registry {
			return Settings{}, fmt.Errorf("%s is set by images.proxy and also in images.build_args or images.base_registries; keep one", name)
		}
	}
	s.Proxy = variables
	return s, nil
}

// For returns the settings to build a Dockerfile with: the arguments that it
// declares, and the proxy.
func (s Settings) For(dockerfile []byte) Settings {
	if len(s.Registries) == 0 && len(s.Args) == 0 {
		return Settings{Proxy: s.Proxy}
	}
	global, all := declared(string(dockerfile))
	pick := func(values map[string]string, names map[string]bool) map[string]string {
		picked := map[string]string{}
		for name, value := range values {
			if names[name] {
				picked[name] = value
			}
		}
		return picked
	}
	return Settings{Registries: pick(s.Registries, global), Args: pick(s.Args, all), Proxy: s.Proxy}
}

// Identity adds the arguments that may change an image to the hash that
// identifies it. Without any, the hash stays as it is.
func (s Settings) Identity(hash string) string {
	if len(s.Args) == 0 {
		return hash
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\x00build-args", hash)
	for _, name := range slices.Sorted(maps.Keys(s.Args)) {
		fmt.Fprintf(sum, "\x00%s=%s", name, s.Args[name])
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// All returns every argument to build with.
func (s Settings) All() map[string]string {
	all := maps.Clone(s.Registries)
	if all == nil {
		all = map[string]string{}
	}
	maps.Copy(all, s.Args)
	maps.Copy(all, s.Proxy)
	return all
}

// String lists what an image is built with, for its log; "" is nothing.
func (s Settings) String() string {
	var text strings.Builder
	list := func(title string, values map[string]string) {
		for _, name := range slices.Sorted(maps.Keys(values)) {
			fmt.Fprintf(&text, "%s %s=%s\n", title, name, values[name])
		}
	}
	list("Base registry", s.Registries)
	list("Build argument", s.Args)
	proxy := maps.Clone(s.Proxy)
	maps.DeleteFunc(proxy, func(name, _ string) bool { return name != strings.ToUpper(name) })
	list("Proxy", proxy)
	return text.String()
}

var (
	escapeDirective = regexp.MustCompile("(?i)^#\\s*escape\\s*=\\s*([\\\\`])\\s*$")
	parserDirective = regexp.MustCompile(`^#\s*[A-Za-z]+\s*=`)
	heredoc         = regexp.MustCompile(`<<-?["']?([A-Za-z_][A-Za-z0-9_]*)["']?`)
)

// declared returns the names a Dockerfile declares with ARG: those before the
// first FROM, which are the only ones a FROM can use, and all of them. Being
// wrong is mild: Docker warns about an argument that is not declared, and one
// that is missed keeps the Dockerfile's default.
func declared(dockerfile string) (global, all map[string]bool) {
	global, all = map[string]bool{}, map[string]bool{}
	lines := strings.Split(strings.ReplaceAll(strings.TrimPrefix(dockerfile, "\ufeff"), "\r\n", "\n"), "\n")
	escape := `\`
	for _, line := range lines {
		if !parserDirective.MatchString(line) {
			break
		}
		if match := escapeDirective.FindStringSubmatch(line); match != nil {
			escape = match[1]
		}
	}
	started := false
	for i := 0; i < len(lines); i++ {
		instruction := ""
		for ; i < len(lines); i++ {
			line := strings.TrimSpace(lines[i])
			if line == "" || strings.HasPrefix(line, "#") {
				if instruction == "" {
					break
				}
				continue // Docker skips these within a continued instruction.
			}
			rest, continued := strings.CutSuffix(line, escape)
			instruction += rest + " "
			if !continued {
				break
			}
		}
		fields := strings.Fields(instruction)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			started = true
		case "ARG":
			for _, field := range fields[1:] {
				name, _, _ := strings.Cut(field, "=")
				if validName.MatchString(name) {
					all[name] = true
					global[name] = global[name] || !started
				}
			}
		case "RUN", "COPY", "ADD":
			for _, match := range heredoc.FindAllStringSubmatch(instruction, -1) {
				for end := i + 1; end < len(lines); end++ {
					if strings.TrimLeft(lines[end], "\t") == match[1] {
						i = end
						break
					}
				}
			}
		}
	}
	return global, all
}
