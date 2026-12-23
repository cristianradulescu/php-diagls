//go:build !unix

package container

import "os/exec"

// killProcessGroupOnCancel does nothing here: cancelling kills only the shell.
func killProcessGroupOnCancel(_ *exec.Cmd) {}
