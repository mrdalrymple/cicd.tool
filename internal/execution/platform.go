package execution

import (
	"fmt"
	"strings"
)

type Platform struct {
	OS   string
	Arch string
}

func ParsePlatform(value string) (Platform, error) {
	parts := strings.Split(strings.TrimSpace(value), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Platform{}, fmt.Errorf("platform must use OS/architecture format")
	}
	return Platform{OS: parts[0], Arch: parts[1]}, nil
}

func (p Platform) String() string {
	if p.OS == "" || p.Arch == "" {
		return ""
	}
	return p.OS + "/" + p.Arch
}

func (p Platform) Supported() bool {
	return (p.OS == "linux" || p.OS == "windows") &&
		(p.Arch == "amd64" || p.Arch == "arm64")
}

type RegisteredAgent struct {
	ID        string
	Platforms []string
	Available bool
}

func (a RegisteredAgent) Supports(platform string) bool {
	if !a.Available {
		return false
	}
	for _, registered := range a.Platforms {
		if registered == platform {
			return true
		}
	}
	return false
}

func SelectAgent(agents []RegisteredAgent, platform string) (RegisteredAgent, error) {
	for _, agent := range agents {
		if agent.Supports(platform) {
			return agent, nil
		}
	}
	return RegisteredAgent{}, fmt.Errorf("no registered worker supports platform %q", platform)
}
