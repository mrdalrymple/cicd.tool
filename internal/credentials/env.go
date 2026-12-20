package credentials

import (
	"fmt"
	"os"
	"strings"
)

type Resolver interface {
	Resolve(reference string) (string, error)
}

type Environment struct{}

func (Environment) Resolve(reference string) (string, error) {
	var name string
	switch {
	case strings.HasPrefix(reference, "env://"):
		name = strings.TrimSpace(strings.TrimPrefix(reference, "env://"))
	case strings.HasPrefix(reference, "env:"):
		name = strings.TrimSpace(strings.TrimPrefix(reference, "env:"))
	default:
		return "", fmt.Errorf("unsupported secret reference %q", reference)
	}
	if name == "" {
		return "", fmt.Errorf("secret reference %q has no environment variable name", reference)
	}
	value, ok := os.LookupEnv(name)
	if !ok || value == "" {
		return "", fmt.Errorf("secret reference %q is unresolved", reference)
	}
	return value, nil
}
