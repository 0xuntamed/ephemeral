//go:build unix

package provider

import (
	"os"
	"os/exec"
	"syscall"
)

// interruptOnCancel lets Terraform stop cleanly when its context ends. The separate process
// group keeps a terminal's Ctrl-C from reaching Terraform as well: a second interrupt makes it
// exit at once without releasing the state lock.
func interruptOnCancel(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
}
