//go:build unix

package builtin

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup puts a shell command in its own process group and
// makes the context's cancellation kill the whole group, not just the shell.
//
// exec.CommandContext kills only the direct child: a `git push` or `curl`
// started by `/bin/sh -c` survives the timeout and keeps the output pipe open,
// so CombinedOutput blocks reading the pipe until the grandchild exits on its
// own — the command's timeout does not actually free the worker slot. That is
// how a stalled Forgejo push held a slot for ~15 minutes past a 30s timeout
// (NAVI-728). Killing -pgid takes the shell and everything it spawned with it.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
