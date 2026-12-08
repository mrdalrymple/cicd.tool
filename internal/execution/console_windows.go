package execution

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// detachConsole gives the command its own hidden console. wsl.exe changes the
// output mode of the console it is attached to, even with redirected output,
// so that "\n" no longer returns to the first column. The long-running WSL
// holder would otherwise leave this process's log lines stair-stepping.
func detachConsole(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}
