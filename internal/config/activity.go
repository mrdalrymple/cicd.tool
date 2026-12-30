package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultActivityRetention is how long the events on the Activity page are
// kept: enough to watch what is going on.
const DefaultActivityRetention = 6 * time.Hour

// Period is a length of time in whole hours or days, or "never" for one that
// does not end.
type Period struct {
	text   string
	length time.Duration
}

// UnmarshalYAML accepts forms such as 6h and 7d, and "never".
func (p *Period) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Value == "never" {
		*p = Period{text: node.Value}
		return nil
	}
	unit := time.Hour
	number, isHours := strings.CutSuffix(node.Value, "h")
	if !isHours {
		var isDays bool
		if number, isDays = strings.CutSuffix(node.Value, "d"); isDays {
			unit = 24 * time.Hour
		} else {
			number = ""
		}
	}
	// The upper limit, about a century, keeps the length from overflowing.
	count, err := strconv.Atoi(number)
	if err != nil || count < 1 || count > int(36500*24*time.Hour/unit) {
		return fmt.Errorf("line %d: %q is not a number of hours or days, such as 6h or 7d, or \"never\"", node.Line, node.Value)
	}
	*p = Period{text: node.Value, length: time.Duration(count) * unit}
	return nil
}

// MarshalYAML writes the form that was read.
func (p Period) MarshalYAML() (any, error) { return p.text, nil }

// IsZero lets omitempty drop an unset period.
func (p Period) IsZero() bool { return p.text == "" }

// ActivityKept is how long activity events are kept; 0 means forever.
func (c Config) ActivityKept() time.Duration {
	if c.ActivityRetention.IsZero() {
		return DefaultActivityRetention
	}
	return c.ActivityRetention.length
}
