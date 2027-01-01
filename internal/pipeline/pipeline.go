package pipeline

import (
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"app/internal/credentials"
	"app/internal/imagename"
	"app/internal/pkgref"
)

type document struct {
	Workflows    yaml.Node        `yaml:"workflows"`
	Functions    yaml.Node        `yaml:"functions"`
	Dependencies yaml.Node        `yaml:"dependencies"`
	Stages       map[string]stage `yaml:"stages"`
	Packages     yaml.Node        `yaml:"packages"`
	Versioning   *versioning      `yaml:"versioning"`
	// Artifacts is only read to explain that packages: replaced it.
	Artifacts yaml.Node `yaml:"artifacts"`
}

// versioning says where the target repository keeps its version file.
type versioning struct {
	File string `yaml:"file"`
}

type stage struct {
	Container yaml.Node `yaml:"container"`
	Inbox     yaml.Node `yaml:"inbox"`
	Steps     []string  `yaml:"steps"`
	Outbox    []string  `yaml:"outbox"`
	// Credentials names the control-repo credentials this stage asks for.
	Credentials []string `yaml:"credentials"`
	// Sign makes this a signing stage, which has nothing else.
	Sign *sign `yaml:"sign"`
}

type sign struct {
	Certificate string   `yaml:"certificate"`
	From        string   `yaml:"from"`
	Files       []string `yaml:"files"`
}

type Pipeline struct {
	Stages map[string]Stage
	// Packages are published by this pipeline, keyed by package name.
	Packages map[string]Package
	// Dependencies are packages it consumes, keyed by the name a stage inbox
	// uses as "dependency.<name>".
	Dependencies map[string]Dependency
	// VersionFile is the version file the pipeline names under
	// versioning.file, or "" when it names none and the default applies.
	VersionFile string
}

type Stage struct {
	Dockerfile string
	Context    string
	Platform   string
	// Name replaces the Dockerfile-derived last segment of the image path.
	Name   string
	Inbox  map[string]string
	Steps  []string
	Outbox []string
	// Credentials are the logical names of credentials the stage requests. The
	// control repo says what each one is and who may use it; a name never
	// carries a value.
	Credentials []string
	// Sign is set for a signing stage: the tool runs a signer from the control
	// repo on another stage's outputs, instead of steps from this repository.
	Sign *Sign
}

// Needs returns the names of the stages whose outputs this stage takes, sorted.
// It is empty, not nil, for a stage that waits for no other.
func (s Stage) Needs() []string {
	needs := []string{}
	if s.Sign != nil {
		needs = append(needs, s.Sign.From)
	}
	for _, source := range s.Inbox {
		if !strings.HasPrefix(source, "dependency.") {
			needs = append(needs, source)
		}
	}
	slices.Sort(needs)
	return slices.Compact(needs)
}

// Sign is what a signing stage signs. It passes on every output of From.
type Sign struct {
	// Certificate is an ID that the control repo gives a meaning.
	Certificate string
	From        string
	// Files are patterns relative to From's outputs, like outbox patterns.
	Files []string
}

type Package struct {
	// Version is the label the package is published under, if any.
	Version string        `yaml:"version"`
	Files   []PackageFile `yaml:"files"`
}

type Dependency struct {
	Package string `yaml:"package"`
	// Version is a label, "commit:<sha>" or "sha256:<digest>".
	Version string `yaml:"version"`
}

type PackageFile struct {
	From string `yaml:"from"`
	To   string `yaml:"to"`
}

func Load(reader io.Reader) (*Pipeline, []string, error) {
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	var doc document
	if err := decoder.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("parse YAML: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, nil, fmt.Errorf("pipeline must contain exactly one YAML document")
		}
		return nil, nil, fmt.Errorf("parse trailing YAML: %w", err)
	}
	order, err := validateDocument(doc)
	if err != nil {
		return nil, nil, err
	}
	result := &Pipeline{Stages: make(map[string]Stage, len(doc.Stages))}
	if doc.Versioning != nil {
		result.VersionFile = doc.Versioning.File
	}
	if result.Dependencies, err = parseDependencies(doc.Dependencies); err != nil {
		return nil, nil, err
	}
	if result.Packages, err = parsePackages(doc.Packages, doc.Stages); err != nil {
		return nil, nil, err
	}
	for name, raw := range doc.Stages {
		if !validIdentifier(name) {
			return nil, nil, fmt.Errorf("stage name %q must contain only letters, numbers, underscores, and hyphens", name)
		}
		if raw.Sign != nil {
			result.Stages[name] = Stage{Sign: &Sign{
				Certificate: raw.Sign.Certificate, From: raw.Sign.From, Files: append([]string(nil), raw.Sign.Files...),
			}}
			continue
		}
		stageInbox, err := parseInbox(name, raw.Inbox)
		if err != nil {
			return nil, nil, err
		}
		for alias := range stageInbox {
			if !validIdentifier(alias) {
				return nil, nil, fmt.Errorf("stage %q inbox alias %q must contain only letters, numbers, underscores, and hyphens", name, alias)
			}
		}
		container, err := parseContainer(name, raw.Container)
		if err != nil {
			return nil, nil, err
		}
		if container.Dockerfile == "" {
			return nil, nil, fmt.Errorf("stage %q container.dockerfile is required", name)
		}
		if container.Context == "" {
			container.Context = "."
		}
		if err := validatePipelinePath(container.Dockerfile); err != nil {
			return nil, nil, fmt.Errorf("stage %q container.dockerfile: %w", name, err)
		}
		if err := validatePipelinePath(container.Context); err != nil {
			return nil, nil, fmt.Errorf("stage %q container.context: %w", name, err)
		}
		if container.Platform != "" {
			if err := validatePlatform(container.Platform); err != nil {
				return nil, nil, fmt.Errorf("stage %q container.platform: %w", name, err)
			}
		}
		for _, output := range raw.Outbox {
			if err := validatePipelinePath(output); err != nil {
				return nil, nil, fmt.Errorf("stage %q outbox path %q: %w", name, output, err)
			}
		}
		seenCredential := map[string]bool{}
		for _, credential := range raw.Credentials {
			if _, err := credentials.ParseRef(credential); err != nil {
				return nil, nil, fmt.Errorf("stage %q: %w", name, err)
			}
			if seenCredential[credential] {
				return nil, nil, fmt.Errorf("stage %q lists credential %q more than once", name, credential)
			}
			seenCredential[credential] = true
		}
		result.Stages[name] = Stage{
			Credentials: append([]string(nil), raw.Credentials...),
			Dockerfile:  container.Dockerfile,
			Context:     container.Context,
			Platform:    container.Platform,
			Name:        container.Name,
			Inbox:       stageInbox,
			Steps:       append([]string(nil), raw.Steps...),
			Outbox:      append([]string(nil), raw.Outbox...),
		}
	}
	return result, order, nil
}

func parsePackages(node yaml.Node, stages map[string]stage) (map[string]Package, error) {
	result := make(map[string]Package)
	if err := decodeEntries(node, "packages", []string{"version", "files"}, &result); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(result))
	for name := range result {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		current := result[name]
		if err := pkgref.ValidateName(name); err != nil {
			return nil, err
		}
		if current.Version != "" {
			if err := pkgref.ValidateLabel(current.Version); err != nil {
				return nil, fmt.Errorf("package %q version: %w", name, err)
			}
		}
		if len(current.Files) == 0 {
			return nil, fmt.Errorf("package %q must have at least one file mapping", name)
		}
		for _, file := range current.Files {
			if strings.TrimSpace(file.From) == "" {
				return nil, fmt.Errorf("package %q has an empty source mapping", name)
			}
			stageName, source, found := strings.Cut(file.From, "/")
			if !found {
				source = "."
			}
			if _, exists := stages[stageName]; !exists {
				return nil, fmt.Errorf("package %q references unknown stage %q", name, stageName)
			}
			if err := validatePipelinePath(source); err != nil {
				return nil, fmt.Errorf("package %q source path: %w", name, err)
			}
			if destination := strings.TrimPrefix(file.To, "/"); destination != "" {
				if err := validatePipelinePath(destination); err != nil {
					return nil, fmt.Errorf("package %q destination path: %w", name, err)
				}
			}
		}
	}
	return result, nil
}

func parseDependencies(node yaml.Node) (map[string]Dependency, error) {
	result := make(map[string]Dependency)
	if err := decodeEntries(node, "dependencies", []string{"package", "version"}, &result); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(result))
	for name := range result {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		current := result[name]
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("package dependency names must be non-empty strings")
		}
		if err := pkgref.ValidateName(current.Package); err != nil {
			return nil, fmt.Errorf("dependency %q: %w", name, err)
		}
		if _, err := pkgref.ParseSelector(current.Version); err != nil {
			return nil, fmt.Errorf("dependency %q version: %w", name, err)
		}
	}
	return result, nil
}

// decodeEntries decodes a mapping of named mappings, rejecting unknown keys,
// which decoding a yaml.Node would otherwise ignore.
func decodeEntries(node yaml.Node, section string, keys []string, target any) error {
	if node.Kind == 0 || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("pipeline %s must be a mapping", section)
	}
	for i := 0; i < len(node.Content); i += 2 {
		name, entry := node.Content[i].Value, node.Content[i+1]
		if entry.Kind != yaml.MappingNode {
			return fmt.Errorf("%s entry %q must be a mapping of %s", section, name, strings.Join(keys, " and "))
		}
		for j := 0; j < len(entry.Content); j += 2 {
			if key := entry.Content[j].Value; !slices.Contains(keys, key) {
				return fmt.Errorf("%s entry %q has unknown key %q; use %s", section, name, key, strings.Join(keys, " and "))
			}
		}
	}
	if err := node.Decode(target); err != nil {
		return fmt.Errorf("parse %s: %w", section, err)
	}
	return nil
}

type containerSpec struct {
	Dockerfile string `yaml:"dockerfile"`
	Context    string `yaml:"context"`
	Platform   string `yaml:"platform"`
	Name       string `yaml:"name"`
}

func parseContainer(stageName string, node yaml.Node) (containerSpec, error) {
	var container containerSpec
	if node.Kind == 0 {
		return container, nil
	}
	if err := node.Decode(&container); err != nil {
		return container, fmt.Errorf("stage %q container must declare dockerfile and context: %w", stageName, err)
	}
	if container.Name != "" {
		if err := imagename.ValidateName(container.Name); err != nil {
			return container, fmt.Errorf("stage %q container.name: %w", stageName, err)
		}
	}
	return container, nil
}

// imageNames records which stage first used each image name on a platform.
type imageNames map[[2]string]struct{ stage, dockerfile string }

// claim rejects a second Dockerfile under one name and platform: the two
// images would take the moving "latest" tag from each other.
func (names imageNames) claim(stageName string, container containerSpec) error {
	if container.Dockerfile == "" {
		return nil
	}
	name := container.Name
	if name == "" {
		name = imagename.DockerfileName(container.Dockerfile)
	}
	dockerfile := path.Clean(container.Dockerfile)
	// Compare names as every layout can write them.
	key := [2]string{imagename.Part(name), container.Platform}
	first, taken := names[key]
	if !taken {
		names[key] = struct{ stage, dockerfile string }{stageName, dockerfile}
		return nil
	}
	if first.dockerfile != dockerfile {
		return fmt.Errorf("stages %q and %q both name their image %q but use different Dockerfiles; set container.name on one of them",
			first.stage, stageName, name)
	}
	return nil
}

func validatePipelinePath(value string) error {
	if strings.TrimSpace(value) == "" || path.IsAbs(value) || strings.ContainsAny(value, `\:`) {
		return fmt.Errorf("must be a non-empty relative path")
	}
	clean := path.Clean(value)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("must not escape the source tree")
	}
	return nil
}

func validatePlatform(value string) error {
	parts := strings.Split(value, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("must use OS/architecture format such as linux/amd64")
	}
	if parts[0] != "linux" && parts[0] != "windows" {
		return fmt.Errorf("unsupported operating system %q", parts[0])
	}
	if parts[1] != "amd64" && parts[1] != "arm64" {
		return fmt.Errorf("unsupported architecture %q", parts[1])
	}
	return nil
}

func validIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-') {
			return false
		}
	}
	return true
}

func LoadFile(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open pipeline %q: %w", path, err)
	}
	defer file.Close()

	order, err := Validate(file)
	if err != nil {
		return nil, fmt.Errorf("validate pipeline %q: %w", path, err)
	}
	return order, nil
}

func Validate(reader io.Reader) ([]string, error) {
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	var doc document
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("pipeline must contain exactly one YAML document")
		}
		return nil, fmt.Errorf("parse trailing YAML: %w", err)
	}
	return validateDocument(doc)
}

func validateDocument(doc document) ([]string, error) {
	if len(doc.Stages) == 0 {
		return nil, fmt.Errorf("pipeline must declare at least one stage")
	}
	if doc.Artifacts.Kind != 0 {
		return nil, fmt.Errorf("artifacts: is not supported; declare packages: keyed by package name")
	}
	declaredDependencies, err := parseDependencies(doc.Dependencies)
	if err != nil {
		return nil, err
	}
	if doc.Versioning != nil {
		if err := validatePipelinePath(doc.Versioning.File); err != nil {
			return nil, fmt.Errorf("versioning.file: %w", err)
		}
	}

	if _, err := parsePackages(doc.Packages, doc.Stages); err != nil {
		return nil, err
	}

	dependencies := make(map[string]map[string]struct{}, len(doc.Stages))
	dependents := make(map[string][]string, len(doc.Stages))
	indegree := make(map[string]int, len(doc.Stages))
	stageNames := make([]string, 0, len(doc.Stages))
	for name := range doc.Stages {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("stage name must not be empty")
		}
		dependencies[name] = make(map[string]struct{})
		indegree[name] = 0
		stageNames = append(stageNames, name)
	}
	sort.Strings(stageNames)

	images := imageNames{}
	for _, name := range stageNames {
		current := doc.Stages[name]
		if current.Sign != nil {
			if err := validateSign(name, current, doc.Stages); err != nil {
				return nil, err
			}
			dependencies[name][current.Sign.From] = struct{}{}
			continue
		}
		container, err := parseContainer(name, current.Container)
		if err != nil {
			return nil, err
		}
		if err := images.claim(name, container); err != nil {
			return nil, err
		}
		inboxDependencies, err := parseInbox(name, current.Inbox)
		if err != nil {
			return nil, err
		}
		aliases := make([]string, 0, len(inboxDependencies))
		for alias := range inboxDependencies {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			dependency := inboxDependencies[alias]
			if _, exists := doc.Stages[dependency]; exists {
				dependencies[name][dependency] = struct{}{}
				continue
			}
			if strings.HasPrefix(dependency, "dependency.") {
				packageName := strings.TrimPrefix(dependency, "dependency.")
				if _, exists := declaredDependencies[packageName]; exists {
					continue
				}
				return nil, fmt.Errorf("stage %q inbox %q references unknown package dependency %q", name, alias, packageName)
			}
			return nil, fmt.Errorf("stage %q inbox %q references unknown stage %q", name, alias, dependency)
		}
	}

	for name, stageDependencies := range dependencies {
		for dependency := range stageDependencies {
			dependents[dependency] = append(dependents[dependency], name)
			indegree[name]++
		}
	}
	for name := range dependents {
		sort.Strings(dependents[name])
	}

	ready := make([]string, 0, len(doc.Stages))
	for name, count := range indegree {
		if count == 0 {
			ready = append(ready, name)
		}
	}
	sort.Strings(ready)

	order := make([]string, 0, len(doc.Stages))
	for len(ready) > 0 {
		next := ready[0]
		ready = ready[1:]
		order = append(order, next)
		for _, dependent := range dependents[next] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = append(ready, dependent)
				sort.Strings(ready)
			}
		}
	}
	if len(order) != len(doc.Stages) {
		cycleStages := make([]string, 0)
		for name, count := range indegree {
			if count > 0 {
				cycleStages = append(cycleStages, name)
			}
		}
		sort.Strings(cycleStages)
		return nil, fmt.Errorf("stage dependency cycle detected (unresolved stages: %s)", strings.Join(cycleStages, ", "))
	}
	return order, nil
}

// validateSign checks a signing stage. Everything about how it signs is the
// control repo's to say, so it takes nothing but its own three keys.
func validateSign(name string, current stage, stages map[string]stage) error {
	if current.Container.Kind != 0 || current.Inbox.Kind != 0 || current.Steps != nil || current.Outbox != nil || current.Credentials != nil {
		return fmt.Errorf("stage %q is a signing stage, so it cannot also set container, inbox, steps, outbox or credentials", name)
	}
	if !credentials.ValidID(current.Sign.Certificate) {
		return fmt.Errorf("stage %q sign.certificate %q must be the ID of a certificate the control repo defines", name, current.Sign.Certificate)
	}
	if _, exists := stages[current.Sign.From]; !exists {
		return fmt.Errorf("stage %q sign.from references unknown stage %q", name, current.Sign.From)
	}
	if len(current.Sign.Files) == 0 {
		return fmt.Errorf("stage %q sign.files must list at least one file to sign", name)
	}
	for _, pattern := range current.Sign.Files {
		if err := validatePipelinePath(pattern); err != nil {
			return fmt.Errorf("stage %q sign.files path %q: %w", name, pattern, err)
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("stage %q sign.files pattern %q: %w", name, pattern, err)
		}
	}
	return nil
}

func parseInbox(stageName string, node yaml.Node) (map[string]string, error) {
	if node.Kind == 0 || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		return map[string]string{}, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("stage %q inbox must map aliases to upstream stage names", stageName)
	}
	result := make(map[string]string, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		aliasNode, sourceNode := node.Content[i], node.Content[i+1]
		if aliasNode.Kind != yaml.ScalarNode || strings.TrimSpace(aliasNode.Value) == "" {
			return nil, fmt.Errorf("stage %q inbox aliases must be non-empty strings", stageName)
		}
		if _, exists := result[aliasNode.Value]; exists {
			return nil, fmt.Errorf("stage %q has duplicate inbox alias %q", stageName, aliasNode.Value)
		}
		if sourceNode.Kind != yaml.ScalarNode || strings.TrimSpace(sourceNode.Value) == "" {
			return nil, fmt.Errorf("stage %q inbox %q must name an upstream stage", stageName, aliasNode.Value)
		}
		result[aliasNode.Value] = sourceNode.Value
	}
	return result, nil
}
