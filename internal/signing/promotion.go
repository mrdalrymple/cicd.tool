package signing

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
)

// Promotion is a way to release a finished build: it signs again with another
// profile, and publishes the result under that profile.
type Promotion struct {
	Profile  string   `yaml:"profile"`
	Eligible Eligible `yaml:"eligible"`
	// Tag is the pattern of the Git tags that start this promotion. Empty means
	// that no tag does. A repository can have its own.
	Tag TagPattern `yaml:"tag,omitempty"`
}

// RepositoryPromotion is what one repository changes about a promotion.
type RepositoryPromotion struct {
	// Tag replaces the promotion's pattern; "" means that no tag of this
	// repository starts it.
	Tag *TagPattern `yaml:"tag,omitempty"`
}

// TagPattern is the name of a release tag, with "{version}" in place of the
// version, such as "v{version}".
type TagPattern string

const tagVersion = "{version}"

// Tag returns the tag that releases a version.
func (p TagPattern) Tag(version string) string {
	return strings.Replace(string(p), tagVersion, version, 1)
}

// Match returns the version a tag names. Only digits and dots count as one, so
// tags such as "v2-beta" or "vendor" are not taken for release tags.
func (p TagPattern) Match(tag string) (version string, ok bool) {
	before, after, found := strings.Cut(string(p), tagVersion)
	if !found || len(tag) <= len(before)+len(after) || !strings.HasPrefix(tag, before) || !strings.HasSuffix(tag, after) {
		return "", false
	}
	version = tag[len(before) : len(tag)-len(after)]
	return version, strings.Trim(version, "0123456789.") == ""
}

func (p TagPattern) validate() error {
	if strings.Count(string(p), tagVersion) != 1 {
		return fmt.Errorf("%q must contain %s once, such as v%s, so that a tag names the version it releases", string(p), tagVersion, tagVersion)
	}
	name := p.Tag("1.0")
	if strings.ContainsAny(name, " ~^:?*[\\{}") || strings.ContainsFunc(name, unicode.IsControl) ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") ||
		strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasPrefix(name, ".") || strings.Contains(name, "/.") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") {
		return fmt.Errorf("%q is not a name Git allows for a tag", string(p))
	}
	return nil
}

// ReleaseTags returns the tag pattern of each promotion that tags of a
// repository start.
func (s Settings) ReleaseTags(repository RepositorySettings) map[string]TagPattern {
	patterns := map[string]TagPattern{}
	for name, promotion := range s.Promotions {
		pattern := promotion.Tag
		if own := repository.Promotions[name].Tag; own != nil {
			pattern = *own
		}
		if pattern != "" {
			patterns[name] = pattern
		}
	}
	return patterns
}

// validateTags checks the patterns that apply to a repository.
func (s Settings) validateTags(repository RepositorySettings) error {
	patterns := s.ReleaseTags(repository)
	used := map[TagPattern]string{}
	for _, name := range sortedKeys(patterns) {
		if err := patterns[name].validate(); err != nil {
			return fmt.Errorf("signing.promotions.%s.tag: %w", name, err)
		}
		if other, taken := used[patterns[name]]; taken {
			return fmt.Errorf("signing.promotions: %s and %s have the same tag %q, so a tag would not say which one it starts", other, name, patterns[name])
		}
		used[patterns[name]] = name
	}
	return nil
}

// Eligible says which builds may be promoted.
type Eligible struct {
	// ReachableFrom are patterns for branches, in which "*" does not cross "/".
	// The build's commit has to be on one of them.
	ReachableFrom []string `yaml:"reachable_from"`
}

// EligibleFrom reports whether a commit on these branches may be promoted.
func (p Promotion) EligibleFrom(branches []string) bool {
	return slices.ContainsFunc(branches, func(branch string) bool {
		return slices.ContainsFunc(p.Eligible.ReachableFrom, func(pattern string) bool {
			matched, _ := path.Match(pattern, branch) // validated
			return matched
		})
	})
}

func (s Settings) validatePromotions() error {
	for _, name := range sortedKeys(s.Promotions) {
		promotion := s.Promotions[name]
		where := "signing.promotions." + name
		if !ValidID(name) {
			return fmt.Errorf("%s: a promotion's name must be made of letters, numbers, dots, underscores and hyphens", where)
		}
		if err := s.validateProfile(promotion.Profile); err != nil {
			return fmt.Errorf("%s.profile: %w", where, err)
		}
		if promotion.Profile == s.DefaultProfile {
			return fmt.Errorf("%s.profile %q is the default profile, which ordinary builds already sign with", where, promotion.Profile)
		}
		if len(promotion.Eligible.ReachableFrom) == 0 {
			return fmt.Errorf("%s.eligible.reachable_from is required: list the branches whose commits may be promoted, such as [main, \"release/*\"]", where)
		}
		for _, pattern := range promotion.Eligible.ReachableFrom {
			if _, err := path.Match(pattern, ""); err != nil || pattern == "" {
				return fmt.Errorf("%s.eligible.reachable_from: %q is not a branch name pattern", where, pattern)
			}
		}
	}
	return s.validateTags(RepositorySettings{})
}
