package signing

import (
	"fmt"
	"path"
	"slices"
)

// Promotion is a way to release a finished build: it signs again with another
// profile, and publishes the result under that profile.
type Promotion struct {
	Profile  string   `yaml:"profile"`
	Eligible Eligible `yaml:"eligible"`
	// Who is not supported yet. It is read only to be refused: a rule that
	// looks enforced and is not would be worse than none.
	Who []string `yaml:"who,omitempty"`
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
		if len(promotion.Who) > 0 {
			return fmt.Errorf("%s.who is not supported yet: the server does not know who its users are, so it could not enforce it; "+
				"anyone who can use the server or its workspace can promote", where)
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
	return nil
}
