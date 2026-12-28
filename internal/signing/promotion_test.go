package signing

import (
	"strings"
	"testing"
)

func TestPromotionsAreChecked(t *testing.T) {
	settings := func(promotion Promotion) Settings {
		return Settings{
			Profiles: []string{"preprod", "production"}, DefaultProfile: "preprod",
			Promotions: map[string]Promotion{"release": promotion},
		}
	}
	main := Eligible{ReachableFrom: []string{"main", "release/*"}}
	if err := settings(Promotion{Profile: "production", Eligible: main}).Validate(anyCredential); err != nil {
		t.Fatal(err)
	}
	for want, promotion := range map[string]Promotion{
		"not listed under signing.profiles": {Profile: "other", Eligible: main},
		"is the default profile":            {Profile: "preprod", Eligible: main},
		"reachable_from is required":        {Profile: "production"},
		"not a branch name pattern":         {Profile: "production", Eligible: Eligible{ReachableFrom: []string{"["}}},
		"could not enforce it":              {Profile: "production", Eligible: main, Who: []string{"managers"}},
	} {
		if err := settings(promotion).Validate(anyCredential); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: error = %v, want %q", promotion, err, want)
		}
	}
}

func TestEligibleFromBranches(t *testing.T) {
	promotion := Promotion{Eligible: Eligible{ReachableFrom: []string{"main", "release/*"}}}
	for branch, want := range map[string]bool{"main": true, "release/1.0": true, "release/1.0/fix": false, "feature": false} {
		if got := promotion.EligibleFrom([]string{"other", branch}); got != want {
			t.Errorf("eligible from %q = %v", branch, got)
		}
	}
	if promotion.EligibleFrom(nil) {
		t.Error("a commit on no branch is eligible")
	}
}
