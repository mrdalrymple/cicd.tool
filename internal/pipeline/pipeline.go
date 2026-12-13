package pipeline

import (
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"cicd/internal/imagename"
)

type document struct {
	Workflows    yaml.Node        `yaml:"workflows"`
	Functions    yaml.Node        `yaml:"functions"`
	Dependencies yaml.Node        `yaml:"dependencies"`
	Stages       map[string]stage `yaml:"stages"`
	Artifacts    yaml.Node        `yaml:"artifacts"`
}

type stage struct {
	Container yaml.Node `yaml:"container"`
	Inbox     yaml.Node `yaml:"inbox"`
	Steps     []string  `yaml:"steps"`
	Outbox    []string  `yaml:"outbox"`
}

type Pipeline struct {
	Stages    map[string]Stage
	Artifacts map[string]Artifact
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
}

type Artifact struct {
	Package string
	Version string
	Files   []ArtifactFile
}

type ArtifactFile struct {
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
	result := &Pipeline{
		Stages:    make(map[string]Stage, len(doc.Stages)),
		Artifacts: make(map[string]Artifact),
	}
	for name, raw := range doc.Stages {
		if !validIdentifier(name) {
			return nil, nil, fmt.Errorf("stage name %q must contain only letters, numbers, underscores, and hyphens", name)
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
		result.Stages[name] = Stage{
			Dockerfile: container.Dockerfile,
			Context:    container.Context,
			Platform:   container.Platform,
			Name:       container.Name,
			Inbox:      stageInbox,
			Steps:      append([]string(nil), raw.Steps...),
			Outbox:     append([]string(nil), raw.Outbox...),
		}
	}
	var artifacts map[string]struct {
		Package string         `yaml:"package"`
		Version string         `yaml:"version"`
		Files   []ArtifactFile `yaml:"files"`
	}
	if doc.Artifacts.Kind != 0 && doc.Artifacts.Tag != "!!null" {
		if err := doc.Artifacts.Decode(&artifacts); err != nil {
			return nil, nil, fmt.Errorf("parse artifacts: %w", err)
		}
		for name, artifact := range artifacts {
			if !validIdentifier(name) || strings.TrimSpace(artifact.Package) == "" || len(artifact.Files) == 0 {
				return nil, nil, fmt.Errorf("artifact %q must have a name, package, and at least one file mapping", name)
			}
			for _, file := range artifact.Files {
				if strings.TrimSpace(file.From) == "" {
					return nil, nil, fmt.Errorf("artifact %q has an empty source mapping", name)
				}
				source := file.From
				if stageName, sourcePattern, found := strings.Cut(file.From, "/"); found {
					source = sourcePattern
					if _, exists := result.Stages[stageName]; !exists {
						return nil, nil, fmt.Errorf("artifact %q references unknown stage %q", name, stageName)
					}
				} else if _, exists := result.Stages[source]; !exists {
					return nil, nil, fmt.Errorf("artifact %q references unknown stage %q", name, source)
				} else {
					source = "."
				}
				if err := validatePipelinePath(source); err != nil {
					return nil, nil, fmt.Errorf("artifact %q source path: %w", name, err)
				}
				destination := strings.TrimPrefix(file.To, "/")
				if destination != "" {
					if err := validatePipelinePath(destination); err != nil {
						return nil, nil, fmt.Errorf("artifact %q destination path: %w", name, err)
					}
				}
			}
			result.Artifacts[name] = Artifact{Package: artifact.Package, Version: artifact.Version, Files: artifact.Files}
		}
	}
	return result, order, nil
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
	declaredDependencies, err := parseDeclaredDependencies(doc.Dependencies)
	if err != nil {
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

func parseDeclaredDependencies(node yaml.Node) (map[string]struct{}, error) {
	result := make(map[string]struct{})
	if node.Kind == 0 || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		return result, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("pipeline dependencies must be a mapping")
	}
	for i := 0; i < len(node.Content); i += 2 {
		name := node.Content[i]
		if name.Kind != yaml.ScalarNode || strings.TrimSpace(name.Value) == "" {
			return nil, fmt.Errorf("package dependency names must be non-empty strings")
		}
		if _, exists := result[name.Value]; exists {
			return nil, fmt.Errorf("duplicate package dependency %q", name.Value)
		}
		result[name.Value] = struct{}{}
	}
	return result, nil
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
