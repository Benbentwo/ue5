//go:build darwin || linux

package server

import (
	"os"
	"syscall"
)

// Relaunch replaces this process with `bin server daemon`. The process id
// stays the same, so a supervisor (a LaunchAgent, systemd) still owns the
// daemon and it keeps the session it was started in, including Keychain
// access. Call it only after the daemon has fully shut down. It returns only
// on failure.
func Relaunch(bin string) error {
	return syscall.Exec(bin, []string{bin, "server", "daemon"}, os.Environ())
}
