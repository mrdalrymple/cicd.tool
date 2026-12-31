package execution

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// TestLiveOutputHelper is the command that stands in for docker.
func TestLiveOutputHelper(t *testing.T) {
	if os.Getenv("LIVE_OUTPUT_HELPER") == "" {
		t.Skip("run by TestOutputIsLiveBeforeTheCommandEnds")
	}
	fmt.Fprintln(os.Stderr, "early")
	for {
		if _, err := os.Stat(os.Getenv("LIVE_OUTPUT_HELPER")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Fprintln(os.Stdout, "late")
	os.Exit(3)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestOutputIsLiveBeforeTheCommandEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	release := t.TempDir() + "/release"
	var live bytes.Buffer
	output, err := runHoldingStdin(ctx, runOptions{env: []string{"LIVE_OUTPUT_HELPER=" + release}, live: writerFunc(func(p []byte) (int, error) {
		live.Write(p)
		// The command ends only once its first line has arrived here.
		if bytes.Contains(live.Bytes(), []byte("early")) {
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Error(err)
			}
		}
		return len(p), nil
	})}, os.Args[0], "-test.run=^TestLiveOutputHelper$")
	if err == nil || ctx.Err() != nil {
		t.Fatalf("err = %v, want the command's own exit status", err)
	}
	if string(output) != "early\nlate\n" || live.String() != string(output) {
		t.Fatalf("output %q, live %q", output, live.String())
	}
}
