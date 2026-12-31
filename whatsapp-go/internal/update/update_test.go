package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"askmywa/internal/config"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.3.1", "0.3.0", true}, {"0.10.0", "0.9.9", true}, {"1.0.0", "0.99.99", true},
		{"0.3.0", "0.3.0", false}, {"0.2.9", "0.3.0", false},
		{"0.3.0", "0.3.0-rc1", true}, {"0.3.0-rc1", "0.3.0", false}, {"0.3.0-rc2", "0.3.0-rc1", true},
		{"0.3.0", "dev", false}, {"dev", "0.3.0", false}, {"server", "0.1.0", false}, {"", "0.1.0", false},
		{"v0.4.0", "0.3.0", false}, {"0.4", "0.3.0", false}, {"0.04.0", "0.3.0", false}, {"../1.0.0", "0.3.0", false},
		{"0.4.0-/../../x", "0.3.0", false}, {`0.4.0-..\x`, "0.3.0", false}, {"0.4.0-", "0.3.0", false},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// A typo here would cut installed copies off from every later release.
func TestPublicKeysAreValid(t *testing.T) {
	keys, err := trusted()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0].Equal(keys[1]) {
		t.Errorf("want the release key and a different spare, got %d keys", len(keys))
	}
}

// trust makes a signing key this test's programs trust.
func trust(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	spare, _, _ := ed25519.GenerateKey(nil)
	old := publicKeys
	publicKeys = base64.StdEncoding.EncodeToString(spare) + ", " + base64.StdEncoding.EncodeToString(pub)
	t.Cleanup(func() { publicKeys = old })
	return key
}

func TestManifestSignature(t *testing.T) {
	key := trust(t)
	data, err := Sign(Manifest{Version: "0.4.0", Files: map[string]File{"linux-amd64": {URL: "u", SHA256: "s", Size: 1}}}, key)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Open(data)
	if err != nil || m.Version != "0.4.0" || m.Files["linux-amd64"].URL != "u" {
		t.Fatalf("a signed manifest: %+v, %v", m, err)
	}
	if _, err := Open(bytes.Replace(data, []byte("0.4.0"), []byte("0.5.0"), 1)); err == nil {
		t.Error("a changed manifest was accepted")
	}
	_, stranger, _ := ed25519.GenerateKey(nil)
	forged, _ := Sign(m, stranger)
	if _, err := Open(forged); err == nil {
		t.Error("another key was accepted")
	}
	noVersion, _ := Sign(Manifest{Version: "../../x"}, key)
	if _, err := Open(noVersion); err == nil {
		t.Error("a version that is not one was accepted")
	}
	publicKeys = ""
	if _, err := Open(data); err == nil {
		t.Error("a build without keys accepted an update")
	}
}

func testUpdater(t *testing.T, version string) *Updater {
	t.Helper()
	return New(config.FromDataDir(t.TempDir()), version)
}

// put pretends that version was downloaded.
func put(t *testing.T, u *Updater, version string) {
	t.Helper()
	p := u.program(version)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestNewVersionIsTriedByTheServiceFirst(t *testing.T) {
	installed := testUpdater(t, "0.3.0")
	if v := installed.Pick(true); v != "" {
		t.Fatalf("nothing downloaded: %q", v)
	}
	put(t, installed, "0.4.0")
	if err := installed.activate("0.4.0"); err != nil {
		t.Fatal(err)
	}
	if v := installed.Pick(false); v != "" {
		t.Errorf("the MCP server runs %q before the service confirmed it", v)
	}
	if v := installed.Pick(true); v != "0.4.0" {
		t.Errorf("the service runs %q", v)
	}
	running := &Updater{Dir: installed.Dir, Version: "0.4.0"}
	if err := running.confirm(); err != nil {
		t.Fatal(err)
	}
	if v := installed.Pick(false); v != "0.4.0" {
		t.Errorf("once confirmed, the MCP server runs %q", v)
	}
	if st := installed.State(); st.Starts != 0 || !st.Confirmed {
		t.Errorf("state %+v", st)
	}
}

func TestVersionThatDoesNotStayUpIsDropped(t *testing.T) {
	installed := testUpdater(t, "0.3.0")
	put(t, installed, "0.4.0")
	put(t, installed, "0.5.0")
	_ = installed.activate("0.4.0")
	good := &Updater{Dir: installed.Dir, Version: "0.4.0"}
	_ = good.confirm()
	put(t, installed, "0.5.0")
	if err := good.activate("0.5.0"); err != nil {
		t.Fatal(err)
	}
	for i := range maxStarts {
		if v := installed.Pick(true); v != "0.5.0" {
			t.Fatalf("start %d runs %q", i+1, v)
		}
		if v := installed.Pick(false); v != "0.4.0" {
			t.Fatalf("meanwhile the MCP server runs %q", v)
		}
	}
	for _, service := range []bool{true, false} {
		if v := installed.Pick(service); v != "0.4.0" {
			t.Errorf("after %d failed starts, service=%v runs %q", maxStarts, service, v)
		}
	}
	if st := installed.State(); len(st.Refused) != 1 || st.Refused[0] != "0.5.0" {
		t.Errorf("refused: %v", st.Refused)
	}
}

func TestFirstVersionDroppedGoesBackToTheInstalledProgram(t *testing.T) {
	installed := testUpdater(t, "0.3.0")
	put(t, installed, "0.4.0")
	_ = installed.activate("0.4.0")
	for range maxStarts {
		installed.Pick(true)
	}
	if v := installed.Pick(true); v != "" {
		t.Errorf("runs %q", v)
	}
}

func TestNoInternetIsNotTheVersionsFault(t *testing.T) {
	installed := testUpdater(t, "0.3.0")
	put(t, installed, "0.4.0")
	_ = installed.activate("0.4.0")
	running := &Updater{Dir: installed.Dir, Version: "0.4.0"}
	for range 3 * maxStarts {
		if v := installed.Pick(true); v != "0.4.0" {
			t.Fatalf("runs %q", v)
		}
		running.NotItsFault()
	}
}

func TestProgramInstalledByHandWinsWhenNewer(t *testing.T) {
	u := testUpdater(t, "0.3.0")
	put(t, u, "0.4.0")
	_ = u.activate("0.4.0")
	_ = (&Updater{Dir: u.Dir, Version: "0.4.0"}).confirm()
	for _, v := range []string{"0.4.0", "0.5.0"} {
		if got := (&Updater{Dir: u.Dir, Version: v}).Pick(true); got != "" {
			t.Errorf("installed %s hands over to %q", v, got)
		}
	}
	// A damaged state or a deleted version leaves the installed program.
	_ = os.RemoveAll(filepath.Join(u.Dir, "0.4.0"))
	if got := u.Pick(true); got != "" {
		t.Errorf("a deleted version runs: %q", got)
	}
	_ = os.WriteFile(u.statePath(), []byte("{"), 0o600)
	if got := u.Pick(true); got != "" {
		t.Errorf("a damaged state runs %q", got)
	}
}

func TestOldVersionsAreRemoved(t *testing.T) {
	u := testUpdater(t, "0.3.0")
	for _, v := range []string{"0.4.0", "0.5.0", "0.6.0"} {
		put(t, u, v)
		if err := u.activate(v); err != nil {
			t.Fatal(err)
		}
		u = &Updater{Dir: u.Dir, Version: v}
		if err := u.confirm(); err != nil {
			t.Fatal(err)
		}
	}
	left, _ := filepath.Glob(filepath.Join(u.Dir, "0.*"))
	if len(left) != 2 || filepath.Base(left[0]) != "0.5.0" || filepath.Base(left[1]) != "0.6.0" {
		t.Errorf("left: %v", left)
	}
}

func TestTurningUpdatesOff(t *testing.T) {
	trust(t)
	u := testUpdater(t, "0.3.0")
	if ok, why := u.Enabled(); !ok {
		t.Fatalf("a release does not update itself: %s", why)
	}
	for range 2 {
		if err := u.SetAuto(false); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := u.Enabled(); ok {
		t.Error("still on")
	}
	for range 2 {
		if err := u.SetAuto(true); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := u.Enabled(); !ok {
		t.Error("still off")
	}
	for _, v := range []string{"dev", "server"} {
		if ok, _ := testUpdater(t, v).Enabled(); ok {
			t.Errorf("a %s build updates itself", v)
		}
	}
	t.Setenv(config.ProgramEnv, "/opt/homebrew/Cellar/askmywa/0.3.0/bin/askmywa")
	if ok, why := u.Enabled(); ok || !strings.Contains(why, "brew upgrade") {
		t.Errorf("a Homebrew install updates itself (%s)", why)
	}
}

func TestSwitchWaitsAndObeysTheSetting(t *testing.T) {
	trust(t)
	old := pace
	pace = "1ms"
	defer func() { pace = old }()
	u := testUpdater(t, "0.3.0")
	resumed := 0
	// after tries, the service is idle; before is called at each try.
	after := func(tries int, before func()) func() (func(), bool) {
		return func() (func(), bool) {
			before()
			tries--
			return func() { resumed++ }, tries < 0
		}
	}
	ctx := context.Background()
	if u.switchTo(ctx, "0.4.0", after(3, func() { _ = u.SetAuto(false) })) || u.State().Active != "" {
		t.Error("switched although updates were turned off during the wait")
	}
	_ = u.SetAuto(true)
	if !u.switchTo(ctx, "0.4.0", after(3, func() {})) || u.State().Active != "0.4.0" || resumed != 0 {
		t.Errorf("did not switch once idle: %+v, resumed %d", u.State(), resumed)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if u.switchTo(stopped, "0.5.0", after(3, func() {})) {
		t.Error("switched while the service was stopping")
	}
	// The state cannot be written: the service must accept requests again.
	u.Dir = filepath.Join(u.statePath(), "x")
	if u.switchTo(ctx, "0.5.0", after(0, func() {})) || resumed != 1 {
		t.Errorf("left paused after a failed switch (resumed %d)", resumed)
	}
}

func TestDue(t *testing.T) {
	now := time.Now()
	for next, want := range map[time.Time]bool{{}: true, now.Add(-time.Hour): true, now.Add(time.Hour): false, now.AddDate(3, 0, 0): true} {
		if due(next) != want {
			t.Errorf("due(%s) = %v", next, !want)
		}
	}
}

type entry struct {
	name string
	mode int64
	link string
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.name)), Typeflag: tar.TypeReg}
		if e.link != "" {
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.link == "" {
			_, _ = w.Write([]byte(e.name))
		}
	}
	w.Close()
	gz.Close()
	return b.Bytes()
}

func TestUnpack(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a")
	try := func(goos string, data []byte) (string, error) {
		dir := filepath.Join(t.TempDir(), "out")
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, unpack(file, dir, goos)
	}
	app := "p/askmywa.app/Contents/"
	dir, err := try("darwin", tarball(t, entry{name: "p/README.md", mode: 0o644}, entry{name: "p/askmywa", link: "askmywa.app/Contents/MacOS/askmywa"},
		entry{name: app + "Info.plist", mode: 0o644}, entry{name: app + "MacOS/askmywa", mode: 0o755}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, programIn("darwin"))); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("unpacked %v", left)
	}
	if dir, err = try("linux", tarball(t, entry{name: "p/LICENSE", mode: 0o644}, entry{name: "p/askmywa", mode: 0o755})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "askmywa")); err != nil {
		t.Error(err)
	}
	for name, data := range map[string][]byte{
		"no program":  tarball(t, entry{name: "p/README.md", mode: 0o644}),
		"link inside": tarball(t, entry{name: app + "MacOS/askmywa", link: "/bin/sh"}),
		"way out":     tarball(t, entry{name: "p/askmywa.app/../../../evil", mode: 0o755}, entry{name: app + "MacOS/askmywa", mode: 0o755}),
		"not a tar":   []byte("hello"),
	} {
		if _, err := try("darwin", data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, n := range []string{"p/README.md", "p/askmywa.exe"} {
		w, _ := z.Create(n)
		_, _ = w.Write([]byte(n))
	}
	z.Close()
	if dir, err = try("windows", b.Bytes()); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "askmywa.exe" {
		t.Errorf("unpacked %v", left)
	}
}

// The archive must be the signed one, whatever the server answers.
func TestDownloadIsChecked(t *testing.T) {
	key := trust(t)
	good := tarball(t, entry{name: "p/askmywa", mode: 0o755})
	sum := sha256.Sum256(good)
	served := good
	var manifest []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/update.json" {
			_, _ = w.Write(manifest)
			return
		}
		_, _ = w.Write(served)
	}))
	defer srv.Close()
	old := manifestURL
	manifestURL = srv.URL + "/update.json"
	defer func() { manifestURL = old }()
	f := File{URL: srv.URL + "/a", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(good))}
	publish := func(v string) {
		manifest, _ = Sign(Manifest{Version: v, Files: map[string]File{Platform(): f}}, key)
	}

	u := testUpdater(t, "0.3.0")
	ctx := context.Background()
	for v, want := range map[string]bool{"0.3.0": false, "0.2.0": false, "0.4.0": true} {
		publish(v)
		if m, err := u.find(ctx); err != nil || (m != nil) != want {
			t.Errorf("release %s: %v, %v", v, m, err)
		}
	}
	publish("0.4.0")
	_ = u.save(State{Refused: []string{"0.4.0"}})
	if m, err := u.find(ctx); m != nil || err != nil {
		t.Errorf("a refused version is offered again: %v, %v", m, err)
	}

	dst := filepath.Join(t.TempDir(), "a")
	if err := download(ctx, f, dst); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"changed": append([]byte("x"), good[1:]...), "longer": append(bytes.Clone(good), 0), "cut": good[:len(good)-1]} {
		served = body
		if err := download(ctx, f, dst); err == nil {
			t.Errorf("a %s archive was accepted", name)
		}
	}
	// This archive holds no real program: it is refused before any use.
	served = good
	if err := u.install(ctx, &Manifest{Version: "0.4.0", Files: map[string]File{Platform(): f}}); err == nil {
		t.Error("a program that does not run was accepted")
	}
	if _, err := os.Stat(filepath.Join(u.Dir, "0.4.0")); err == nil {
		t.Error("the refused version was left on disk")
	}
}
