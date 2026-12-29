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
		"must contain {version} once":       {Profile: "production", Eligible: main, Tag: "release"},
		"not a name Git allows":             {Profile: "production", Eligible: main, Tag: "v {version}"},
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

func TestTagPatterns(t *testing.T) {
	for _, test := range []struct{ pattern, tag, version string }{
		{"v{version}", "v1.4.12.7", "1.4.12.7"},
		{"v{version}", "v1.4", "1.4"},
		{"v{version}", "v", ""},
		{"v{version}", "vendor", ""},
		{"v{version}", "v1.4-beta", ""},
		{"app/{version}-prod", "app/1.2.3.4-prod", "1.2.3.4"},
		{"app/{version}-prod", "app/-prod", ""},
		{"", "v1", ""},
	} {
		version, ok := TagPattern(test.pattern).Match(test.tag)
		if ok != (test.version != "") || ok && version != test.version {
			t.Errorf("%q matches %q = %q, %v", test.pattern, test.tag, version, ok)
		}
		if ok && TagPattern(test.pattern).Tag(version) != test.tag {
			t.Errorf("%q does not make %q again", test.pattern, test.tag)
		}
	}
}

func TestRepositoriesHaveTheirOwnTags(t *testing.T) {
	pattern := func(text string) *TagPattern { p := TagPattern(text); return &p }
	main := Eligible{ReachableFrom: []string{"main"}}
	settings := Settings{Profiles: []string{"preprod", "production", "beta"}, DefaultProfile: "preprod",
		Promotions: map[string]Promotion{
			"production": {Profile: "production", Eligible: main, Tag: "v{version}"},
			"beta":       {Profile: "beta", Eligible: main},
		}}
	if err := settings.Validate(anyCredential); err != nil {
		t.Fatal(err)
	}
	if got := settings.ReleaseTags(RepositorySettings{}); len(got) != 1 || got["production"] != "v{version}" {
		t.Errorf("shared tags = %v", got)
	}
	own := RepositorySettings{Promotions: map[string]RepositoryPromotion{"production": {Tag: pattern("")}, "beta": {Tag: pattern("b{version}")}}}
	if err := settings.ValidateRepository(own, anyCredential); err != nil {
		t.Fatal(err)
	}
	if got := settings.ReleaseTags(own); len(got) != 1 || got["beta"] != "b{version}" {
		t.Errorf("the repository's tags = %v", got)
	}
	for want, promotions := range map[string]map[string]RepositoryPromotion{
		"is not defined under": {"other": {}},
		"have the same tag":    {"beta": {Tag: pattern("v{version}")}},
		"must contain":         {"beta": {Tag: pattern("beta")}},
	} {
		err := settings.ValidateRepository(RepositorySettings{Promotions: promotions}, anyCredential)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}
