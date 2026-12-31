// Package update keeps askmywa up to date by itself.
//
// The program the user installed (the Claude Desktop extension, the
// installer, an archive) never changes. The background service looks once a
// day for a newer release, downloads it into <data-dir>/updates/<version>,
// and switches to it. From then on the installed program, whenever it is
// started, hands over to the newest version there.
//
// A release is accepted only when its manifest (update.json) is signed with
// a key this program trusts and the archive has the size and SHA-256 the
// manifest gives; versions only go up. It must then answer `version` and an
// MCP handshake before it is used, and a version whose service does not
// stay up is dropped for the one before (see State).
package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"askmywa/internal/config"
)

// maxStarts is how many times the service may start on a new version
// without staying up before that version is dropped.
const maxStarts = 3

// ErrRestart is returned by the service when it must start again, on
// another version.
var ErrRestart = errors.New("restarting on another version")

// Updater manages the versions under Dir.
type Updater struct {
	Dir string // <data-dir>/updates
	// Version is the version of the running program.
	Version string
	Log     *slog.Logger
}

// New returns the updater of a data directory.
func New(paths config.Paths, version string) *Updater {
	return &Updater{Dir: paths.UpdateDir, Version: version, Log: slog.New(slog.DiscardHandler)}
}

// State is what <data-dir>/updates/state.json holds.
type State struct {
	// Active is the downloaded version in use; empty for the installed program.
	Active string `json:"active,omitempty"`
	// Confirmed is true once the service has stayed up on Active. Until
	// then only the service runs it; everything else keeps to Previous.
	Confirmed bool `json:"confirmed,omitempty"`
	// Starts counts the service's starts on Active before that.
	Starts int `json:"starts,omitempty"`
	// Previous is the version used before Active; empty for the installed program.
	Previous string `json:"previous,omitempty"`
	// Refused are the versions that did not stay up.
	Refused []string `json:"refused,omitempty"`
	// NextCheck is when to look for a new release.
	NextCheck time.Time `json:"next_check,omitzero"`
}

func (u *Updater) statePath() string { return filepath.Join(u.Dir, "state.json") }

// State reads the state; a missing or damaged file means the installed
// program is in use.
func (u *Updater) State() State {
	var st State
	raw, err := os.ReadFile(u.statePath())
	if err != nil || json.Unmarshal(raw, &st) != nil {
		return State{}
	}
	return st
}

func (u *Updater) save(st State) error {
	if err := os.MkdirAll(u.Dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := u.statePath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	// Windows refuses the rename while another process reads the file.
	for try := 0; ; try++ {
		if err = os.Rename(tmp, u.statePath()); err == nil || try == 20 {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Enabled reports whether this copy of askmywa updates itself, and if not,
// why, in plain words.
func (u *Updater) Enabled() (bool, string) {
	switch {
	case !Released(u.Version) || !HasKeys():
		return false, "this build does not update itself"
	case strings.Contains(filepath.ToSlash(config.Program()), "/Cellar/"):
		return false, "Homebrew updates it: brew upgrade askmywa"
	case u.isOff():
		return false, "automatic updates are turned off"
	}
	return true, ""
}

func (u *Updater) offPath() string { return filepath.Join(u.Dir, "off") }

func (u *Updater) isOff() bool {
	_, err := os.Stat(u.offPath())
	return err == nil
}

// SetAuto turns automatic updates on or off. Turning them off keeps the
// version in use.
func (u *Updater) SetAuto(on bool) error {
	if on == !u.isOff() {
		return nil
	}
	if on {
		return os.Remove(u.offPath())
	}
	if err := os.MkdirAll(u.Dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(u.offPath(), nil, 0o600)
}

// program returns the path of the program in a downloaded version.
func (u *Updater) program(version string) string {
	return filepath.Join(u.Dir, version, programIn(runtime.GOOS))
}

// programIn is where the program is in the release archive of goos.
func programIn(goos string) string {
	switch goos {
	case "darwin":
		return filepath.Join("askmywa.app", "Contents", "MacOS", "askmywa")
	case "windows":
		return "askmywa.exe"
	}
	return "askmywa"
}

// Pick returns the downloaded version to run instead of the installed
// program, or "" to stay on it. service is true for the background service,
// the one that tries a new version first.
func (u *Updater) Pick(service bool) string {
	st := u.State()
	usable := func(v string) bool {
		if !Newer(v, u.Version) {
			return false // the user installed something newer by hand
		}
		_, err := os.Stat(u.program(v))
		return err == nil
	}
	if usable(st.Active) {
		if st.Confirmed {
			return st.Active
		}
		if service && st.Starts < maxStarts {
			st.Starts++
			// An uncounted start could loop forever on a broken version.
			if err := u.save(st); err == nil {
				return st.Active
			}
		} else if service {
			u.Log.Error("the new version does not stay up: going back", "version", st.Active, "to", st.Previous)
			st = u.drop(st)
			_ = u.save(st)
		}
	}
	for _, v := range []string{st.Previous, st.Active} {
		if v == st.Active && !st.Confirmed {
			continue
		}
		if usable(v) {
			return v
		}
	}
	return ""
}

// drop goes back to the version before Active and never tries Active again.
func (u *Updater) drop(st State) State {
	if !slices.Contains(st.Refused, st.Active) {
		st.Refused = append(st.Refused, st.Active)
	}
	st.Active, st.Previous, st.Confirmed, st.Starts = st.Previous, "", true, 0
	return st
}

// activate makes version the one the service starts next.
func (u *Updater) activate(version string) error {
	st := u.State()
	previous := ""
	if st.Active == u.Version { // running a downloaded version, not the installed one
		previous = u.Version
	}
	st.Active, st.Previous, st.Confirmed, st.Starts = version, previous, false, 0
	return u.save(st)
}

// trying reports whether the running program is a new version not confirmed yet.
func (u *Updater) trying(st State) bool { return st.Active == u.Version && !st.Confirmed }

// confirm records that the running version works, and removes the versions
// no longer needed.
func (u *Updater) confirm() error {
	st := u.State()
	if !u.trying(st) {
		return nil
	}
	st.Confirmed, st.Starts = true, 0
	if err := u.save(st); err != nil {
		return err
	}
	u.clean(st)
	return nil
}

// NotItsFault takes back the count of the current start: the service
// stopped for a reason the new version has nothing to do with, such as no
// internet connection.
func (u *Updater) NotItsFault() {
	if st := u.State(); u.trying(st) && st.Starts > 0 {
		st.Starts--
		_ = u.save(st)
	}
}

// clean removes the downloaded versions that are neither active nor the
// one to go back to. On Windows a version still running stays until later.
func (u *Updater) clean(st State) {
	entries, _ := os.ReadDir(u.Dir)
	for _, e := range entries {
		if e.IsDir() && e.Name() != st.Active && e.Name() != st.Previous && e.Name() != u.Version {
			_ = os.RemoveAll(filepath.Join(u.Dir, e.Name()))
		}
	}
}

// Describe says how this copy is kept up to date, in plain words.
func (u *Updater) Describe() string {
	if ok, why := u.Enabled(); !ok {
		return why
	}
	if st := u.State(); len(st.Refused) > 0 {
		return fmt.Sprintf("automatic; version %s did not start on this computer and was skipped", st.Refused[len(st.Refused)-1])
	}
	return "automatic"
}
