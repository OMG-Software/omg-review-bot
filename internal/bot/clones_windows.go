package bot

import (
	"os/exec"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/windows"
)

// diskFreeNow returns the bytes the bot may still write where dir is.
func diskFreeNow(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, err
	}
	return int64(free), nil
}

// stopWithChildren makes cmd, when its context ends, end together with the
// processes it started, which could otherwise go on writing.
func stopWithChildren(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		// Windows' own taskkill, not whichever the search path has first.
		if dir, err := windows.GetSystemDirectory(); err == nil {
			_ = exec.Command(filepath.Join(dir, "taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		}
		return cmd.Process.Kill() // in case taskkill couldn't
	}
}
