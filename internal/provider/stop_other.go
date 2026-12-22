//go:build !unix

package provider

import "os/exec"

// interruptOnCancel keeps the default of killing the process: Go cannot interrupt a child
// process on Windows.
func interruptOnCancel(*exec.Cmd) {}
