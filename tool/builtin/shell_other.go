//go:build !unix

package builtin

import "os/exec"

// configureProcessGroup is a no-op on platforms without process groups: the
// default exec.CommandContext kill of the direct child applies.
func configureProcessGroup(*exec.Cmd) {}
