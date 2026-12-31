//go:build !windows

package update

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"askmywa/internal/config"
)

// HandOver replaces this process with the newest version Pick allows, with
// the same arguments. It returns when there is none, or when it did not
// start: this program then does the work itself.
func (u *Updater) HandOver(service bool) error {
	if os.Getenv(config.ProgramEnv) != "" {
		return nil // already handed over
	}
	version := u.Pick(service)
	if version == "" {
		return nil
	}
	program := u.program(version)
	env := append(os.Environ(), config.ProgramEnv+"="+config.Program())
	u.Log.Info("handing over", "from", u.Version, "to", version)
	err := syscall.Exec(program, append([]string{program}, os.Args[1:]...), env)
	u.Log.Warn("could not start the downloaded version", "version", version, "error", err)
	return nil
}

// Restart starts the service again, from the installed program when this is
// a downloaded version. When it returns nil, the caller starts over itself.
func (u *Updater) Restart() error {
	program := os.Getenv(config.ProgramEnv)
	if program == "" {
		return nil
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, config.ProgramEnv+"=") })
	return syscall.Exec(program, append([]string{program}, os.Args[1:]...), env)
}

func hideWindow(*exec.Cmd) {}
