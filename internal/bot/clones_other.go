//go:build !linux && !darwin && !windows

package bot

import (
	"errors"
	"os/exec"
)

// diskFreeNow: not known here, so only the clones' own size is limited.
func diskFreeNow(string) (int64, error) { return 0, errors.ErrUnsupported }

func stopWithChildren(*exec.Cmd) {}
