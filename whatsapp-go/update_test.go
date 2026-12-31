package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"askmywa/internal/config"
	"askmywa/internal/ipc"
	"askmywa/internal/update"
)

// release is a fake GitHub release: update.json and one archive per version.
type release struct {
	mu       sync.Mutex
	files    map[string][]byte
	key      ed25519.PrivateKey
	url      string
	manifest []byte
}

func (r *release) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.URL.Path == "/update.json" {
		if r.manifest == nil {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(r.manifest)
		return
	}
	_, _ = w.Write(r.files[req.URL.Path])
}

// publish makes program the newest release.
func (r *release) publish(t *testing.T, version, program string, key ed25519.PrivateKey) {
	t.Helper()
	data := archive(t, program)
	sum := sha256.Sum256(data)
	path := "/" + version
	raw, err := update.Sign(update.Manifest{Version: version, Files: map[string]update.File{
		update.Platform(): {URL: r.url + path, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}}}, key)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[path], r.manifest = data, raw
}

// archive packs program like the release archive of this system.
func archive(t *testing.T, program string) []byte {
	t.Helper()
	bin, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if runtime.GOOS == "windows" {
		z := zip.NewWriter(&b)
		w, err := z.Create("askmywa/askmywa.exe")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(bin)
		z.Close()
		return b.Bytes()
	}
	name := "askmywa/askmywa"
	if runtime.GOOS == "darwin" {
		name = "askmywa/askmywa.app/Contents/MacOS/askmywa"
	}
	gz, _ := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	w := tar.NewWriter(gz)
	if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(bin)
	w.Close()
	gz.Close()
	return b.Bytes()
}

// TestUpdateEndToEnd runs real programs: an installed 1.0.0 whose service
// updates itself to 1.1.0, then refuses a release signed with another key
// and recovers from one that does not start.
func TestUpdateEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds five programs")
	}
	pub, key, _ := ed25519.GenerateKey(nil)
	_, stranger, _ := ed25519.GenerateKey(nil)
	rel := &release{files: map[string][]byte{}, key: key}
	srv := httptest.NewServer(rel)
	defer srv.Close()
	rel.url = srv.URL

	// Short: the socket path is limited to 103 bytes.
	dir, err := os.MkdirTemp("", "am")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	build := func(version, pkg, extra string) string {
		out := filepath.Join(dir, "askmywa-"+version)
		if runtime.GOOS == "windows" {
			out += ".exe"
		}
		const u = "askmywa/internal/update."
		flags := strings.Join([]string{"-X main.version=" + version, "-X " + u + "manifestURL=" + srv.URL + "/update.json",
			"-X " + u + "publicKeys=" + base64.StdEncoding.EncodeToString(pub), "-X " + u + "pace=300ms", extra}, " ")
		cmd := exec.Command("go", "build", "-ldflags", flags, "-o", out, pkg)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", version, err, msg)
		}
		return out
	}
	installed := build("1.0.0", ".", "")
	good, forged := build("1.1.0", ".", ""), build("1.2.0", ".", "")
	broken, quitter := build("1.3.0", "./testdata/broken", ""), build("1.4.0", "./testdata/broken", "-X main.clean=1")

	paths := config.FromDataDir(filepath.Join(dir, "d"))
	logs := filepath.Join(dir, "daemon.log")
	// Like launchd, systemd or the task scheduler: start again after a stop.
	ctx, stop := context.WithCancel(context.Background())
	var service sync.WaitGroup
	service.Add(1)
	go func() {
		defer service.Done()
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, installed, "daemon", "--background", "--data-dir", paths.DataDir, "--log-file", logs)
			cmd.Env = append(os.Environ(), "ASKMYWA_DATA_DIR="+paths.DataDir)
			if err := cmd.Run(); err == nil && runtime.GOOS == "windows" {
				return // the task scheduler only restarts after a failure
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		stop()
		service.Wait()
		if t.Failed() {
			log, _ := os.ReadFile(logs)
			t.Logf("service log:\n%s", log)
		}
	})

	client := ipc.NewClient(paths.Socket)
	state := update.New(paths, "1.0.0")
	serviceVersion := func() string {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		st, err := client.Status(ctx)
		if err != nil {
			return ""
		}
		return st.Version
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not after 90 s; service %q, state %+v", what, serviceVersion(), state.State())
			}
		}
	}
	// serveVersion is the version an MCP client gets from the installed program.
	serveVersion := func() string {
		cmd := exec.Command(installed, "serve", "--data-dir", paths.DataDir)
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(in, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n")
		line, _ := bufio.NewReader(out).ReadString('\n')
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("serve: %v", err)
		}
		for _, v := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0"} {
			if strings.Contains(line, `"version":"`+v+`"`) {
				return v
			}
		}
		return line
	}

	waitFor("the installed version starts", func() bool { return serviceVersion() == "1.0.0" })
	if v := serveVersion(); v != "1.0.0" {
		t.Errorf("before any update, MCP clients get %q", v)
	}

	rel.publish(t, "1.1.0", good, key)
	waitFor("the service updates itself", func() bool { return serviceVersion() == "1.1.0" && state.State().Confirmed })
	if v := serveVersion(); v != "1.1.0" {
		t.Errorf("after the update, MCP clients get %q", v)
	}
	if out, err := exec.Command(installed, "status", "--data-dir", paths.DataDir).Output(); err != nil || !bytes.Contains(out, []byte(`"version": "1.1.0"`)) {
		t.Errorf("status: %v\n%s", err, out)
	}

	// A daemon run by hand uses the confirmed version, and leaves the state alone.
	before := state.State()
	other := config.FromDataDir(filepath.Join(dir, "e"))
	if err := os.MkdirAll(filepath.Dir(other.UpdateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(other.UpdateDir, os.DirFS(paths.UpdateDir)); err != nil {
		t.Fatal(err)
	}
	pending := update.New(other, "1.0.0")
	if err := os.WriteFile(filepath.Join(other.UpdateDir, "state.json"), []byte(`{"active":"1.1.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	byHand := exec.Command(installed, "daemon", "--data-dir", other.DataDir, "--pair", "wait")
	if err := byHand.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor("the daemon run by hand starts", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		st, err := ipc.NewClient(other.Socket).Status(ctx)
		return err == nil && st.Version == "1.0.0"
	})
	_ = byHand.Process.Kill()
	_ = byHand.Wait()
	if st := pending.State(); st.Starts != 0 || state.State().Active != before.Active {
		t.Errorf("a daemon run by hand counted as a start: %+v", st)
	}

	// Nor does a server update itself.
	server := config.FromDataDir(filepath.Join(dir, "s"))
	atServer := exec.Command(installed, "daemon", "--background", "--data-dir", server.DataDir, "--http-addr", "127.0.0.1:0")
	atServer.Env = append(os.Environ(), "ASKMYWA_HTTP_TOKEN="+strings.Repeat("t", 64))
	if err := atServer.Start(); err != nil {
		t.Fatal(err)
	}

	rel.publish(t, "1.2.0", forged, stranger)
	time.Sleep(3 * time.Second) // ten checks at this pace
	if st, err := ipc.NewClient(server.Socket).Status(ctx); err != nil || st.Version != "1.0.0" {
		t.Errorf("the server runs %q (%v)", st.Version, err)
	}
	if st := update.New(server, "1.0.0").State(); !st.NextCheck.IsZero() {
		t.Errorf("the server looked for an update: %+v", st)
	}
	_ = atServer.Process.Kill()
	_ = atServer.Wait()
	if v, st := serviceVersion(), state.State(); v != "1.1.0" || st.Active != "1.1.0" {
		t.Errorf("a release signed with another key: service %q, state %+v", v, st)
	}

	for version, program := range map[string]string{"1.3.0": broken, "1.4.0": quitter} {
		rel.publish(t, version, program, key)
		waitFor("the service goes back from "+version, func() bool {
			return slices.Contains(state.State().Refused, version) && serviceVersion() == "1.1.0"
		})
	}
	if v := serveVersion(); v != "1.1.0" {
		t.Errorf("after going back, MCP clients get %q", v)
	}
	time.Sleep(2 * time.Second)
	if v := serviceVersion(); v != "1.1.0" {
		t.Errorf("the refused version came back: %q", v)
	}
	// Stopping the installed program stops the version it handed over to.
	stop()
	service.Wait()
	waitFor("the service stops", func() bool { return serviceVersion() == "" })
	if raw, _ := os.ReadFile(logs); bytes.Contains(raw, []byte("1.2.0")) {
		t.Error("the forged version was used")
	}
}

type fakeRunner struct {
	ours     bool
	restarts int
}

func (f *fakeRunner) Runs(config.Paths) bool { return f.ours }
func (f *fakeRunner) Restart() error         { f.restarts++; return nil }

type fakeStatus struct {
	st  ipc.StatusResult
	err error
}

func (f fakeStatus) Status(context.Context) (ipc.StatusResult, error) { return f.st, f.err }

func TestServiceRestartsAfterAnExtensionUpdate(t *testing.T) {
	old := version
	version = "0.3.0"
	defer func() { version = old }()
	for name, c := range map[string]struct {
		ours   bool
		status fakeStatus
		want   int
	}{
		"before 0.3.0":    {true, fakeStatus{}, 1},
		"older":           {true, fakeStatus{st: ipc.StatusResult{Version: "0.3.0-rc1"}}, 1},
		"same":            {true, fakeStatus{st: ipc.StatusResult{Version: "0.3.0"}}, 0},
		"newer":           {true, fakeStatus{st: ipc.StatusResult{Version: "0.4.0"}}, 0},
		"source build":    {true, fakeStatus{st: ipc.StatusResult{Version: "dev"}}, 0},
		"another program": {false, fakeStatus{}, 0},
		"linking":         {true, fakeStatus{st: ipc.StatusResult{Pairing: true}}, 0},
		"stopped":         {true, fakeStatus{err: errors.New("not reachable")}, 0},
	} {
		svc := &fakeRunner{ours: c.ours}
		restartOlder(context.Background(), svc, c.status, config.Paths{}, slog.New(slog.DiscardHandler))
		if svc.restarts != c.want {
			t.Errorf("%s: %d restarts, want %d", name, svc.restarts, c.want)
		}
	}
}

func TestExtensionUpdateSetting(t *testing.T) {
	u := update.New(config.FromDataDir(t.TempDir()), "0.3.0")
	off := func() bool { _, err := os.Stat(filepath.Join(u.Dir, "off")); return err == nil }
	for _, c := range []struct {
		value string
		off   bool
	}{{"", false}, {"${user_config.auto_update}", false}, {"false", true}, {"", true}, {"true", false}, {"true", false}} {
		if err := applyUpdateSetting(u, c.value); err != nil {
			t.Fatal(err)
		}
		if off() != c.off {
			t.Errorf("after %q: off=%v", c.value, off())
		}
	}
}
