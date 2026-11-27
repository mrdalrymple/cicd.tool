package pipeline

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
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

	for _, name := range stageNames {
		current := doc.Stages[name]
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
