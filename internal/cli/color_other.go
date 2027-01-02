//go:build !windows

package cli

import "os"

// enableColor reports whether a terminal shows colors.
func enableColor(*os.File) bool { return os.Getenv("TERM") != "dumb" }
