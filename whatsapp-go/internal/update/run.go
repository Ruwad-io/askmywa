package update

import (
	"context"
	"math/rand/v2"
	"time"
)

// pace, when set, replaces every delay below with one short one. The
// end-to-end test sets it at build time.
var pace = ""

func delay(d time.Duration) time.Duration {
	if short, err := time.ParseDuration(pace); err == nil {
		return short
	}
	return d
}

// Run keeps the background service up to date until ctx is done. It returns
// ErrRestart when a new version is ready and the service should start
// again. pause makes the service refuse new work, once none is in progress.
func (u *Updater) Run(ctx context.Context, pause func() (resume func(), ok bool)) error {
	if u.trying(u.State()) {
		// Long enough to open the archive and reconnect to WhatsApp.
		if !sleep(ctx, delay(time.Minute)) {
			return nil
		}
		if err := u.confirm(); err != nil {
			u.Log.Warn("could not record that the new version works", "error", err)
		} else {
			u.Log.Info("the new version works", "version", u.Version)
		}
	}
	if ok, why := u.Enabled(); !ok {
		u.Log.Info("no automatic updates", "reason", why)
	}
	// Leave the first minutes to the connection and the message history.
	for wait := delay(5 * time.Minute); sleep(ctx, wait); wait = delay(15 * time.Minute) {
		// The clock is read each time: a timer stops while the computer sleeps.
		if ok, _ := u.Enabled(); !ok || !due(u.State().NextCheck) {
			continue
		}
		m, err := u.find(ctx)
		// Spread over the day, so that computers do not all ask at once.
		next := 20*time.Hour + rand.N(8*time.Hour)
		if err != nil { // often no internet connection
			next = 2 * time.Hour
		}
		st := u.State()
		st.NextCheck = time.Now().Add(delay(next))
		if err := u.save(st); err != nil {
			u.Log.Warn("could not save the update state", "error", err)
			continue
		}
		if err != nil {
			u.Log.Warn("could not look for a new version", "error", err)
			continue
		}
		if m == nil {
			continue
		}
		u.Log.Info("downloading a new version", "version", m.Version)
		if err := u.install(ctx, m); err != nil {
			u.Log.Warn("update failed, staying on this version", "version", m.Version, "error", err)
			continue
		}
		if u.switchTo(ctx, m.Version, pause) {
			return ErrRestart
		}
	}
	return nil
}

// switchTo makes version the next one to start, as soon as nothing is in
// progress. On success the service stays paused: it must restart.
func (u *Updater) switchTo(ctx context.Context, version string, pause func() (resume func(), ok bool)) bool {
	for {
		// The download and the wait can be long: updates may be off by now.
		if ok, why := u.Enabled(); !ok {
			u.Log.Info("not switching to the new version", "version", version, "reason", why)
			return false
		}
		if resume, ok := pause(); ok {
			if err := u.activate(version); err != nil {
				u.Log.Warn("could not switch to the new version", "error", err)
				resume()
				return false
			}
			u.Log.Info("switching to a new version", "from", u.Version, "to", version)
			return true
		}
		if !sleep(ctx, delay(5*time.Second)) {
			return false
		}
	}
}

// due reports whether the check planned at next should run. A date far
// ahead comes from a clock that was wrong.
func due(next time.Time) bool {
	now := time.Now()
	return now.After(next) || next.After(now.Add(48*time.Hour))
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
