//go:build !windows

package execution

import "os/exec"

// detachConsole does nothing: only Windows processes share a console mode.
func detachConsole(*exec.Cmd) {}
