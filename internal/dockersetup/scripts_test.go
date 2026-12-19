package dockersetup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The scripts are read by Windows PowerShell 5.1, which treats a file without a
// byte order mark as the system code page, and the Linux script is copied into
// a distro through a pipe encoded the same way. Anything outside ASCII would be
// garbled there, so keep them plain.
func TestScriptsAreASCII(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "scripts", "*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no scripts found: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for number, line := range strings.Split(string(data), "\n") {
			for _, r := range line {
				if r > 127 {
					t.Errorf("%s:%d has a non-ASCII character %q", filepath.Base(file), number+1, r)
					break
				}
			}
		}
	}
}

// The Linux script is run by path inside the distro, never fed to `bash -s`,
// where every program it starts would inherit the rest of the script as stdin.
func TestWSLLauncherRunsTheScriptByPath(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scripts", "setup-docker-wsl.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "'bash', $remoteScript") {
		t.Error("the launcher no longer runs the Linux script by path")
	}
	if strings.Contains(text, "'bash', '-s', '--', '--yes'") {
		t.Error("the launcher feeds the Linux script to bash over stdin")
	}
}
