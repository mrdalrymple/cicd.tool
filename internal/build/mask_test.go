package build

import (
	"bytes"
	"strings"
	"testing"
)

func TestMaskingDoesNotDependOnHowTheOutputIsSplit(t *testing.T) {
	key := "-----BEGIN KEY-----\nAAAA\nBBBB\n-----END KEY-----"
	for _, test := range []struct {
		name, text, want string
		values           []string
	}{
		{"plain", "a token here\n", "a *** here\n", []string{"token"}},
		{"nothing secret", "to to toke\n", "to to toke\n", []string{"token"}},
		{"many lines", "x\n" + key + "\ny", "x\n***\ny", []string{key}},
		{"longest first", "abcdef abc abcde", "*** *** ***de", []string{"abc", "abcdef"}},
		{"starts as it ends", "abcab|abcabcab|abcabx", "***|***|***x", []string{"abcab"}},
		{"overlapping", "xabcdx", "x***x", []string{"ab", "bcd"}},
		{"side by side", "abab", "******", []string{"ab"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := map[string]string{"EMPTY": ""}
			for _, value := range test.values {
				env["V"+value] = value
			}
			if got := maskValues(test.text, env); got != test.want {
				t.Fatalf("masked whole = %q, want %q", got, test.want)
			}
			for first := 0; first <= len(test.text); first++ {
				for second := first; second <= len(test.text); second++ {
					var live bytes.Buffer
					writer := maskTo(&live, env)
					for _, part := range []string{test.text[:first], test.text[first:second], test.text[second:], "\n"} {
						if _, err := writer.Write([]byte(part)); err != nil {
							t.Fatal(err)
						}
					}
					if live.String() != test.want+"\n" {
						t.Fatalf("split at %d and %d = %q, want %q", first, second, live.String(), test.want)
					}
				}
			}
		})
	}
}

func TestTheStartOfAValueIsNeverShownLive(t *testing.T) {
	var live bytes.Buffer
	writer := maskTo(&live, map[string]string{"TOKEN": credentialSecret})
	_, _ = writer.Write([]byte("last full line\nusing " + credentialSecret[:8]))
	if live.String() != "last full line\nusing " {
		t.Fatalf("live = %q", live.String())
	}
	_, _ = writer.Write([]byte("else\n"))
	if want := "last full line\nusing " + credentialSecret[:8] + "else\n"; live.String() != want {
		t.Fatalf("live = %q, want %q", live.String(), want)
	}
}

func BenchmarkMasking(b *testing.B) {
	line := []byte(strings.Repeat("compiling something ordinary ", 1130)[:32<<10])
	env := map[string]string{"TOKEN": credentialSecret, "KEY": strings.Repeat("0123456789abcdef", 200)}
	writer := maskTo(&bytes.Buffer{}, env)
	b.SetBytes(int64(len(line)))
	for b.Loop() {
		_, _ = writer.Write(line)
	}
}
