package packagestore

import (
	"fmt"
	"path"
)

// How a version's files are stored.
const (
	MethodNone    = "none"
	MethodZip     = "zip"
	MethodTarZstd = "tar.zst"
)

// How all of a version's files are downloaded.
const (
	// DownloadRaw sends the stored archive, and zips loose files.
	DownloadRaw = "raw"
	// DownloadZip always sends a zip and keeps nothing.
	DownloadZip = "zip"
	// DownloadZipCached keeps the zip it makes beside the version.
	DownloadZipCached = "zip-cached"
)

// Policy says how a package is stored and downloaded. Unset fields take the
// default. Method and Level apply when a version is published.
type Policy struct {
	Method string `yaml:"method,omitempty"`
	// Level is the compression level; 0 is the method's own default.
	Level    int    `yaml:"level,omitempty"`
	Download string `yaml:"download,omitempty"`
}

// Override replaces parts of the default policy for packages whose name
// matches a pattern, in which "*" does not cross "/".
type Override struct {
	Match  string `yaml:"match"`
	Policy `yaml:",inline"`
}

// Settings are the package policies of a control repo.
type Settings struct {
	Default   Policy     `yaml:"default,omitempty"`
	Overrides []Override `yaml:"overrides,omitempty"`
	// MaxConversions is how many downloads one server converts at once; 0
	// takes DefaultConversions.
	MaxConversions int `yaml:"max_conversions,omitempty"`
}

// apply lays the set fields of another policy over this one. A new method
// does not keep the level chosen for the old one.
func (p Policy) apply(other Policy) Policy {
	if other.Method != "" && other.Method != p.Method {
		p.Method, p.Level = other.Method, 0
	}
	if other.Level != 0 {
		p.Level = other.Level
	}
	if other.Download != "" {
		p.Download = other.Download
	}
	return p
}

func (s Settings) base() Policy {
	return Policy{Method: MethodNone, Download: DownloadRaw}.apply(s.Default)
}

// For returns the policy of a package: the default, with the first matching
// override over it.
func (s Settings) For(name string) Policy {
	for _, override := range s.Overrides {
		if matched, _ := path.Match(override.Match, name); matched {
			return s.base().apply(override.Policy)
		}
	}
	return s.base()
}

func (p Policy) validate() error {
	maxLevel := 0
	switch p.Method {
	case MethodNone:
	case MethodZip:
		maxLevel = 9
	case MethodTarZstd:
		maxLevel = 22
	default:
		return fmt.Errorf("method %q must be %s, %s, or %s", p.Method, MethodNone, MethodZip, MethodTarZstd)
	}
	if p.Level < 0 || p.Level > maxLevel {
		if maxLevel == 0 {
			return fmt.Errorf("level does not apply to method %s", p.Method)
		}
		return fmt.Errorf("level %d for %s must be from 1 to %d", p.Level, p.Method, maxLevel)
	}
	switch p.Download {
	case DownloadRaw, DownloadZip, DownloadZipCached:
		return nil
	}
	return fmt.Errorf("download %q must be %s, %s, or %s", p.Download, DownloadRaw, DownloadZip, DownloadZipCached)
}

// Validate checks the settings. Errors name the offending entry.
func (s Settings) Validate() error {
	if s.MaxConversions < 0 {
		return fmt.Errorf("package_storage.max_conversions %d must be at least 1", s.MaxConversions)
	}
	if err := s.base().validate(); err != nil {
		return fmt.Errorf("package_storage.default: %w", err)
	}
	for index, override := range s.Overrides {
		field := fmt.Sprintf("package_storage.overrides[%d]", index)
		if _, err := path.Match(override.Match, ""); err != nil || override.Match == "" {
			return fmt.Errorf("%s.match %q is not a package name pattern", field, override.Match)
		}
		if err := s.base().apply(override.Policy).validate(); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}
