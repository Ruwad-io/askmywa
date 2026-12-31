package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"askmywa/internal/config"
	"askmywa/internal/ipc"
	"askmywa/internal/update"
)

// handOver runs the newest downloaded version instead of this program, if
// there is one (package update). It returns when this program should go on.
func handOver(paths config.Paths) error { return update.New(paths, version).HandOver(false) }

// runAutoUpdate shows or changes whether askmywa updates itself.
func runAutoUpdate(args []string) error {
	paths, err := config.Default()
	if err != nil {
		return err
	}
	u := update.New(paths, version)
	switch {
	case len(args) == 0:
	case len(args) == 1 && (args[0] == "on" || args[0] == "off"):
		if err := u.SetAuto(args[0] == "on"); err != nil {
			return err
		}
	default:
		return errors.New("usage: askmywa auto-update [on|off]")
	}
	fmt.Println("Updates:", u.Describe())
	return nil
}

// printVersion prints the version of this program and, on a second line,
// the downloaded one that runs instead.
func printVersion() {
	fmt.Println("askmywa", version)
	if os.Getenv(config.ProgramEnv) != "" {
		return // being tried out as an update
	}
	if paths, err := config.Default(); err == nil {
		if v := update.New(paths, version).Pick(false); v != "" {
			fmt.Println("updated to", v)
		}
	}
}

// applyUpdateSetting stores the "Automatic updates" setting of the Claude
// Desktop extension, which only reaches the MCP server, for the background
// service to read.
func applyUpdateSetting(u *update.Updater, value string) error {
	if value != "true" && value != "false" {
		return nil // not run by the extension
	}
	return u.SetAuto(value == "true")
}

// serviceRunner is the part of service.Manager restartOlder needs.
type serviceRunner interface {
	Runs(paths config.Paths) bool
	Restart() error
}

// restartOlder restarts the background service when it still runs an older
// version than this one: the user has just installed a newer extension,
// and would otherwise have to restart the computer.
func restartOlder(ctx context.Context, svc serviceRunner, client statuser, paths config.Paths, log *slog.Logger) {
	if !update.Released(version) || !svc.Runs(paths) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := client.Status(ctx)
	if err != nil || st.Pairing {
		return
	}
	// Before 0.3.0 the service did not say its version.
	if st.Version != "" && !update.Newer(version, st.Version) {
		return
	}
	if err := svc.Restart(); err != nil {
		log.Warn("could not restart the background service on this version", "error", err)
	}
}

type statuser interface {
	Status(ctx context.Context) (ipc.StatusResult, error)
}

// offline reports whether err comes from the internet connection.
func offline(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &op) || errors.As(err, &dns)
}
