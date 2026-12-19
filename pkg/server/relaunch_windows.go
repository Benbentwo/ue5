//go:build windows

package server

import (
	"os/exec"
)

// createBreakawayFromJob lets the new daemon outlive a job object the old one
// runs in (a scheduled task's), when that job allows it.
const createBreakawayFromJob = 0x01000000

// Relaunch starts `bin server daemon` as a detached process in this process's
// session and returns; the caller then exits. Windows cannot replace a
// running image in place, so the new daemon is a child that outlives us.
// Call it only after the daemon has fully shut down.
func Relaunch(bin string) error {
	start := func(extra uint32) error {
		cmd := exec.Command(bin, "server", "daemon")
		setSysProcAttr(cmd)
		cmd.SysProcAttr.CreationFlags |= extra
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	if err := start(createBreakawayFromJob); err == nil {
		return nil
	}
	return start(0) // the job does not allow breakaway
}
