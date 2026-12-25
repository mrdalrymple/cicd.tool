package version

import (
	"errors"
	"strings"
	"testing"
)

func TestParseAcceptsThreeNumbers(t *testing.T) {
	for _, content := range []string{"1.4.12", "1.4.12\n", "1.4.12\r\n", "\xef\xbb\xbf1.4.12\r\n", "  1.4.12  "} {
		number, err := Parse([]byte(content))
		if err != nil {
			t.Fatalf("Parse(%q): %v", content, err)
		}
		if number != (Number{1, 4, 12}) {
			t.Fatalf("Parse(%q) = %v", content, number)
		}
	}
	if number, err := Parse([]byte("0.0.0")); err != nil || number != (Number{}) {
		t.Fatalf("Parse(0.0.0) = %v, %v", number, err)
	}
}

func TestParseRejectsOtherForms(t *testing.T) {
	for _, content := range []string{"", "\n", "1.4", "1.4.12.7", "v1.4.12", "1.4.x", "1..4", "1.04.0", "-1.0.0", "1.0.0\n2.0.0", "99999999999999999999.0.0"} {
		if _, err := Parse([]byte(content)); err == nil {
			t.Fatalf("Parse(%q) succeeded", content)
		}
	}
}

func TestBuildForms(t *testing.T) {
	build := Build{Number: Number{1, 4, 12}, Height: 7, Commit: "3f2a1bc04d9e5566778899aabbccddeeff001122"}
	if got := build.String(); got != "1.4.12.7" {
		t.Fatalf("String() = %q", got)
	}
	if got := build.Full(); got != "1.4.12.7+3f2a1bc04d9e" {
		t.Fatalf("Full() = %q", got)
	}
}

func TestFileFromPipeline(t *testing.T) {
	for content, want := range map[string]string{
		"stages: {}\n":                                DefaultFile,
		"versioning:\n  file: build/VERSION\n":        "build/VERSION",
		"artifacts: old\nversioning: {file: v.txt}\n": "v.txt",
	} {
		got, ok := FileFromPipeline([]byte(content))
		if !ok || got != want {
			t.Fatalf("FileFromPipeline(%q) = %q, %v; want %q", content, got, ok, want)
		}
	}
	if _, ok := FileFromPipeline([]byte("versioning: [")); ok {
		t.Fatal("unreadable YAML was accepted")
	}
}

func TestResolveCountsCommitsWithTheSameVersion(t *testing.T) {
	versions := map[string]string{"e": "1.4.12", "d": "1.4.12", "c": "1.4.12", "b": "1.4.11", "a": "1.4.12"}
	at := func(commit string) (Number, bool, error) {
		number, err := Parse([]byte(versions[commit]))
		return number, err == nil, nil
	}
	for _, test := range []struct {
		commits []string
		want    int
	}{
		{[]string{"e", "d", "c", "b", "a"}, 2}, // stops at the earlier version, not at the older 1.4.12
		{[]string{"c", "b", "a"}, 0},           // the commit that changed the version
		{[]string{"a"}, 0},
	} {
		got, err := Resolve(test.commits, at)
		if err != nil || got.Height != test.want || got.Number != (Number{1, 4, 12}) || got.Commit != test.commits[0] {
			t.Fatalf("Resolve(%v) = %+v, %v; want height %d", test.commits, got, err, test.want)
		}
	}
}

func TestResolveStopsWhereNoVersionIsStated(t *testing.T) {
	at := func(commit string) (Number, bool, error) {
		if commit == "old" {
			return Number{}, false, nil
		}
		return Number{1, 0, 0}, true, nil
	}
	if got, err := Resolve([]string{"new", "mid", "old", "older"}, at); err != nil || got.Height != 1 {
		t.Fatalf("Resolve = %+v, %v; want height 1", got, err)
	}
}

func TestResolveNeedsAVersionAtTheBuildCommit(t *testing.T) {
	at := func(string) (Number, bool, error) { return Number{}, false, nil }
	if _, err := Resolve([]string{"a"}, at); err == nil || !strings.Contains(err.Error(), "states no version") {
		t.Fatalf("Resolve error = %v", err)
	}
	failing := errors.New("read failed")
	if _, err := Resolve([]string{"a"}, func(string) (Number, bool, error) { return Number{}, false, failing }); !errors.Is(err, failing) {
		t.Fatalf("Resolve error = %v, want the read error", err)
	}
}
