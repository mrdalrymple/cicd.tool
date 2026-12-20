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
type Environment struct{}

// Resolve returns the value of the named environment variable. An unset or
// empty variable is an error, never an empty credential.
func (Environment) Resolve(ref string) (string, error) {
	if !envName.MatchString(ref) {
		return "", fmt.Errorf("invalid environment variable name %q", ref)
	}
	value, ok := os.LookupEnv(ref)
	if !ok || value == "" {
		return "", fmt.Errorf("environment variable %s is not set", ref)
	}
	return value, nil
}
