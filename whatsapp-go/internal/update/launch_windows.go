package update

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"askmywa/internal/config"
)

// exitRestart is the exit code of a downloaded version that asks the
// installed program to start the service again.
const exitRestart = 75

// HandOver runs the newest version Pick allows, with the same arguments and
// standard streams, and exits with its exit code: Windows cannot replace a
// running process. It returns when there is no such version, or when it did
// not start: this program then does the work itself.
func (u *Updater) HandOver(service bool) error {
	if os.Getenv(config.ProgramEnv) != "" {
		return nil // already handed over
	}
	for {
		version := u.Pick(service)
		if version == "" {
			return nil
		}
		u.Log.Info("handing over", "from", u.Version, "to", version)
		code, err := runChild(u.program(version), service)
		if err != nil {
			u.Log.Warn("could not start the downloaded version", "version", version, "error", err)
			if !service || u.State().Confirmed {
				return nil
			}
		} else if !service || code != exitRestart && u.State().Confirmed {
			os.Exit(code)
		}
		// The service restarts: at once on request, after a pause when a
		// new version stopped by itself, even with code 0: the task
		// scheduler would not start it again.
		if err != nil || code != exitRestart {
			time.Sleep(delay(10 * time.Second))
		}
	}
}

// Restart starts the service again: a downloaded version exits and leaves
// it to the installed program, which starts over when this returns nil.
func (u *Updater) Restart() error {
	if os.Getenv(config.ProgramEnv) != "" {
		os.Exit(exitRestart)
	}
	return nil
}

// runChild runs program to its end. It is stopped with this process, even
// when this one is killed.
func runChild(program string, hidden bool) (int, error) {
	cmd := exec.Command(program, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), config.ProgramEnv+"="+config.Program())
	if hidden {
		hideWindow(cmd)
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(job)
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	if h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid)); err == nil {
		_ = windows.AssignProcessToJobObject(job, h)
		_ = windows.CloseHandle(h)
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, err
	}
	return cmd.ProcessState.ExitCode(), nil
}

// hideWindow keeps a console window from opening.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
