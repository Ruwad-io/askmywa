// Command askmywa is a single binary that archives a WhatsApp account
// (daemon), exposes it to MCP clients over stdio (serve), and installs
// itself as a background service (install-service / uninstall-service):
// a launchd agent on macOS, a systemd user service on Linux, a scheduled
// task on Windows.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/natefinch/lumberjack.v2"

	"askmywa/internal/config"
	"askmywa/internal/daemon"
	"askmywa/internal/httpdoor"
	"askmywa/internal/ipc"
	"askmywa/internal/mcpserver"
	"askmywa/internal/service"
	"askmywa/internal/store"
	"askmywa/internal/update"
	"askmywa/internal/webhook"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `askmywa — WhatsApp archive and MCP server in one binary

Usage:
  askmywa daemon [--data-dir DIR] [--send-root DIR] [--legacy-store DIR] [--log-file FILE] [--send-only] [--http-addr ADDR]
      Connect to WhatsApp (QR code on first run), archive messages, serve the socket.
      --send-only keeps no message; --http-addr serves the private HTTP door (secret in $ASKMYWA_HTTP_TOKEN);
      --webhook-url posts each live message, text included, signed with $ASKMYWA_WEBHOOK_SECRET.
  askmywa serve [--data-dir DIR]
      MCP server over stdio (for claude_desktop_config.json).
  askmywa import --legacy-store DIR [--data-dir DIR]
      Copy the old bridge's session, sync contact names and import its history, without connecting.
  askmywa install-service [--data-dir DIR] [--send-root DIR] [--legacy-store DIR] [--dry-run] [--no-wait]
      Install and start the background service (` + "launchd on macOS, systemd on Linux, a scheduled task on Windows" + `).
  askmywa uninstall-service
      Stop and remove the background service.
  askmywa link [--phone NUMBER] [--data-dir DIR]
      Link WhatsApp to the running service with a phone-pairing code (no QR code needed).
  askmywa status [--data-dir DIR]
      Show the daemon's connection state and database counts.
  askmywa voice-setup [--languages fr,ar,en] [--data-dir DIR]
      Download the speech models once (about 30 MB per language), so that voice notes are turned into text on this computer.
  askmywa transcribe [--data-dir DIR] FILE.ogg... | --chat NAME [--chat NAME]... [--last 3]
      Print what is said in voice note files, or in the last voice notes of a chat, to try the models. Stores nothing.
  askmywa auto-update [on|off]
      Show or change whether askmywa updates itself (on by default for released versions).
  askmywa version

Environment: ASKMYWA_DATA_DIR, ASKMYWA_SEND_ROOT (WHATSAPP_MCP_* is still read).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "daemon":
		err = runDaemon(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	case "import":
		err = runImport(os.Args[2:])
	case "install-service":
		err = runInstall(os.Args[2:])
	case "uninstall-service":
		err = runUninstall()
	case "link":
		err = runLink(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
	case "voice-setup":
		err = runVoiceSetup(os.Args[2:])
	case "transcribe":
		err = runTranscribe(os.Args[2:])
	case "auto-update":
		err = runAutoUpdate(os.Args[2:])
	case "version", "--version", "-v":
		printVersion()
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func pathFlags(fs *flag.FlagSet) (dataDir, sendRoot *string) {
	dataDir = fs.String("data-dir", "", "data directory (default ~/Library/Application Support/askmywa or $ASKMYWA_DATA_DIR)")
	sendRoot = fs.String("send-root", "", "directory files may be sent from (default <data-dir>/files or $ASKMYWA_SEND_ROOT)")
	return
}

func resolvePaths(dataDir, sendRoot string) (config.Paths, error) {
	p, err := config.Default()
	if err != nil {
		return p, err
	}
	if dataDir != "" {
		abs, err := filepath.Abs(dataDir)
		if err != nil {
			return p, err
		}
		logDir := p.LogDir
		p = config.FromDataDir(abs)
		p.LogDir = logDir
		if root := config.Getenv("SEND_ROOT"); root != "" {
			p.SendRoot = root
		}
	}
	if sendRoot != "" {
		abs, err := filepath.Abs(sendRoot)
		if err != nil {
			return p, err
		}
		p.SendRoot = abs
	}
	return p, nil
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	legacy := fs.String("legacy-store", "", "old whatsapp-bridge/store directory: its session is copied and its history imported on first run")
	logFile := fs.String("log-file", "", "write logs to this file with rotation instead of stderr")
	pairMode := fs.String("pair", "auto", "without a session: qr (show a QR code), wait (wait for connect_whatsapp), or auto (qr in a terminal, wait otherwise)")
	sendOnly := fs.Bool("send-only", os.Getenv("ASKMYWA_SEND_ONLY") == "1", "keep no message (only the session and contact names); for a server that only sends ($ASKMYWA_SEND_ONLY=1)")
	httpAddr := fs.String("http-addr", os.Getenv("ASKMYWA_HTTP_ADDR"), "serve the private HTTP door on this address; the secret is read from $ASKMYWA_HTTP_TOKEN only ($ASKMYWA_HTTP_ADDR)")
	webhookURL := fs.String("webhook-url", os.Getenv("ASKMYWA_WEBHOOK_URL"), "post each live message to this URL, signed with $ASKMYWA_WEBHOOK_SECRET ($ASKMYWA_WEBHOOK_URL)")
	background := fs.Bool("background", false, "run as the background service: never show a QR code, and on Windows close the console window")
	debug := fs.Bool("debug", false, "verbose logging")
	if err := fs.Parse(args); err != nil {
		return err
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	var out io.Writer = os.Stderr
	if *logFile != "" {
		if err := os.MkdirAll(filepath.Dir(*logFile), 0o700); err != nil {
			return err
		}
		out = &lumberjack.Logger{Filename: *logFile, MaxSize: 10, MaxBackups: 5, MaxAge: 30, Compress: true}
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
	if *background {
		detachConsole()
	}
	updater := update.New(paths, version)
	updater.Log = log
	// A daemon run by hand is not the one that tries a new version out.
	if err := updater.HandOver(*background); err != nil {
		return err
	}
	log.Info("askmywa daemon starting", "version", version)
	ctx, cancel := signalContext()
	defer cancel()
	legacyDir := *legacy
	if legacyDir != "" {
		if legacyDir, err = filepath.Abs(legacyDir); err != nil {
			return err
		}
	}
	mode := *pairMode
	if *background && mode == "auto" {
		mode = daemon.PairWait
	}
	switch mode {
	case "auto":
		mode = daemon.PairWait
		if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			mode = daemon.PairQR
		}
	case daemon.PairQR, daemon.PairWait:
	default:
		return fmt.Errorf("invalid --pair %q: use qr, wait or auto", mode)
	}
	var hook *webhook.Config
	if *webhookURL != "" {
		// The secret never travels on the command line.
		hook = &webhook.Config{URL: *webhookURL, Secret: os.Getenv("ASKMYWA_WEBHOOK_SECRET")}
		if err := hook.Validate(); err != nil {
			return err
		}
	}
	if *sendOnly && legacyDir != "" {
		return errors.New("--send-only keeps no message: it cannot import a legacy history (drop --legacy-store)")
	}
	var door *httpdoor.Config
	if *httpAddr != "" {
		// The secret never travels on the command line, where ps would show it.
		door = &httpdoor.Config{Addr: *httpAddr, Token: os.Getenv("ASKMYWA_HTTP_TOKEN"), Limits: httpdoor.Limits{
			PerMinute: envInt("ASKMYWA_HTTP_SENDS_PER_MINUTE", 5), PerDay: envInt("ASKMYWA_HTTP_SENDS_PER_DAY", 40)}}
		if err := door.Validate(); err != nil {
			return err
		}
	}
	opts := daemon.Options{Paths: paths, LegacyStore: legacyDir, Log: log, QROut: os.Stdout, PairMode: mode,
		SendOnly: *sendOnly, HTTP: door, Webhook: hook, Version: version}
	if *background && door == nil && hook == nil {
		// Only the installed service updates itself: a daemon run by hand or
		// by a container stays as it is. So does a server: a restart forgets
		// which sends were already made and which webhooks are waiting.
		opts.Update = updater.Run
	}
	for {
		err := daemon.Run(ctx, opts)
		if err != nil && offline(err) {
			updater.NotItsFault()
		}
		if !errors.Is(err, update.ErrRestart) {
			return err
		}
		if err := updater.Restart(); err != nil {
			return err
		}
		if err := updater.HandOver(true); err != nil {
			return err
		}
	}
}

// envInt reads a positive integer from the environment, or the default.
func envInt(name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && v > 0 {
		return v
	}
	return def
}

func runImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	legacy := fs.String("legacy-store", "", "old whatsapp-bridge/store directory (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *legacy == "" {
		return errors.New("--legacy-store is required")
	}
	legacyDir, err := filepath.Abs(*legacy)
	if err != nil {
		return err
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := signalContext()
	defer cancel()
	d, err := daemon.Prepare(ctx, daemon.Options{Paths: paths, LegacyStore: legacyDir, Log: log})
	if err != nil {
		return err
	}
	defer d.Close()
	counts, err := d.Store().Count(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("session: %s\nmessages.db: %d contacts, %d chats, %d messages\n", paths.SessionDB, counts.Contacts, counts.Chats, counts.Messages)
	return nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	// stdout is the MCP transport: everything else goes to stderr.
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	updater := update.New(paths, version)
	updater.Log = log
	if err := applyUpdateSetting(updater, os.Getenv("ASKMYWA_AUTO_UPDATE")); err != nil {
		log.Warn("could not save the automatic update setting", "error", err)
	}
	if err := updater.HandOver(false); err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	// The send folder is where the user drops files to send; make sure it exists.
	_ = os.MkdirAll(paths.SendRoot, 0o700)
	// The archive may not exist yet (first run of the Claude Desktop
	// extension): the server then starts anyway and opens it on first use.
	var st *store.Store
	if _, err := os.Stat(paths.MessagesDB); err == nil {
		if st, err = store.Open(ctx, paths.MessagesDB, true); err != nil {
			return err
		}
		defer st.Close()
	}
	client := ipc.NewClient(paths.Socket)
	var svc mcpserver.ServiceManager
	if service.Supported() {
		manager := service.Manager{Binary: config.Program()}
		svc = manager
		go restartOlder(ctx, manager, client, paths, log)
	}
	mcpserver.Version = version
	mcpserver.Updates = updater.Describe
	mcpserver.Icons = serverIcons()
	srv := mcpserver.New(st, client, svc, paths, log)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func runInstall(args []string) error {
	fs := flag.NewFlagSet("install-service", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	legacy := fs.String("legacy-store", "", "old whatsapp-bridge/store directory to migrate from on first start")
	dryRun := fs.Bool("dry-run", false, "print the service definition and where it would be written, without installing")
	noWait := fs.Bool("no-wait", false, "return right after starting the service instead of waiting for it to answer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !service.Supported() {
		return service.ErrUnsupported
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	exe := config.Program()
	var extra []string
	if *legacy != "" {
		abs, err := filepath.Abs(*legacy)
		if err != nil {
			return err
		}
		extra = append(extra, "--legacy-store", abs)
	}
	if *dryRun {
		path, content, err := service.Definition(exe, paths, extra)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "# %s would be written to %s\n", service.Name(), path)
		fmt.Print(content)
		return nil
	}
	inst, err := service.Install(exe, paths, extra)
	if err != nil {
		return err
	}
	logFile := filepath.Join(paths.LogDir, "daemon.log")
	fmt.Printf("Installed the %s (%s)\nLogs: %s\n", service.Name(), inst.Path, logFile)
	if inst.Warning != "" {
		fmt.Println("Note:", inst.Warning)
	}
	if *noWait {
		return nil
	}
	// The OS may hold a restarted job for a while (launchd throttles for
	// 10 s), so wait for the daemon to answer before reporting.
	fmt.Println("Waiting for the daemon to connect...")
	client := ipc.NewClient(paths.Socket)
	deadline := time.Now().Add(45 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		st, err := client.Status(ctx)
		cancel()
		if err == nil && st.Connected {
			fmt.Printf("The service is %s and connected as %s\n", service.Status(), st.JID)
			return nil
		}
		if err == nil && !st.LoggedIn {
			fmt.Printf("The service is %s but not linked to WhatsApp yet.\n", service.Status())
			fmt.Println("Ask Claude to connect WhatsApp (it gives you a code to type on your phone), or")
			fmt.Printf("uninstall the service and run `%s daemon` in a terminal to scan a QR code.\n", exe)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the daemon is not connected after 45 s; see %s", logFile)
		}
		time.Sleep(time.Second)
	}
}

func runUninstall() error {
	if err := service.Uninstall(); err != nil {
		return err
	}
	fmt.Println("Removed the", service.Name())
	return nil
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	dataDir, sendRoot := pathFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	paths, err := resolvePaths(*dataDir, *sendRoot)
	if err != nil {
		return err
	}
	if err := handOver(paths); err != nil {
		return err
	}
	fmt.Printf("%s: %s\n", service.Name(), service.Status())
	ctx, cancel := signalContext()
	defer cancel()
	st, err := ipc.NewClient(paths.Socket).Status(ctx)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(st)
}
