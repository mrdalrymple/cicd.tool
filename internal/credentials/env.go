package credentials

import (
	"fmt"
	"os"
	"regexp"
)

// ProviderEnv names the provider that reads the process environment.
const ProviderEnv = "env"

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Environment is the provider that reads environment variables. Its reference
// is the variable name.
type Environment struct {
	// Lookup reads a variable; nil means the process environment.
	Lookup func(string) (string, bool)
}

// Resolve returns the value of the named environment variable. An unset or
// empty variable is an error, never an empty credential.
func (e Environment) Resolve(ref string) (string, error) {
	if !envName.MatchString(ref) {
		return "", fmt.Errorf("invalid environment variable name %q", ref)
	}
	lookup := e.Lookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	value, ok := lookup(ref)
	if !ok || value == "" {
		return "", fmt.Errorf("environment variable %s is not set", ref)
	}
	return value, nil
}
