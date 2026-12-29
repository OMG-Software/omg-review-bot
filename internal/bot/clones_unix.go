//go:build linux || darwin

package bot

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// diskFreeNow returns the bytes the bot may still write where dir is.
func diskFreeNow(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// stopWithChildren makes cmd, when its context ends, end together with the
// processes it started, which could otherwise go on writing.
func stopWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
