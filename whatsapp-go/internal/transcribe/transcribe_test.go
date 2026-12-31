package transcribe

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func gz(t *testing.T, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(body))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestInstall(t *testing.T) {
	ctx := context.Background()
	body := gz(t, "model")
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/m/gone.tzf.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "voice")
	good := Pack{"fr-de", int64(len(body)), hex.EncodeToString(sum[:])}
	run := func(p Pack) error { return install(ctx, srv.Client(), srv.URL+"/m/", dir, []Pack{p}, nil) }

	for name, tc := range map[string]struct {
		pack Pack
		want string
	}{
		"tampered":  {Pack{"fr-de", good.Size, strings.Repeat("0", 64)}, "not the expected one"},
		"too long":  {Pack{"fr-de", good.Size - 5, good.SHA256}, "not the expected one"},
		"not found": {Pack{"gone", good.Size, good.SHA256}, "404"},
	} {
		if err := run(tc.pack); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s left %v", name, left)
		}
	}
	if err := run(good); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "fr-de.tzf.gz")); err != nil || !bytes.Equal(got, body) {
		t.Errorf("installed file: %v", err)
	}
}

func TestPacks(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range append([]Pack{vadPack, lidPack}, packs...) {
		if len(p.SHA256) != 64 || p.Size < 1e6 || seen[p.SHA256] || seen[p.Name] {
			t.Errorf("bad entry %+v", p)
		}
		seen[p.SHA256], seen[p.Name] = true, true
	}
	if n := len(Languages()); n < 60 {
		t.Errorf("only %d languages", n)
	}
	if !Supported() {
		t.Skip("no models on this processor")
	}
	dir := t.TempDir()
	names := func(ps []Pack) string {
		var out []string
		for _, p := range ps {
			out = append(out, p.Name)
		}
		return strings.Join(out, " ")
	}
	got, err := Missing(dir, []string{"fr", " AR", "de", "ku-sorani"})
	if err != nil || names(got) != "silero_vad tinylid fr-de ar ku" {
		t.Errorf("missing: %q, %v", names(got), err)
	}
	if _, err := Missing(dir, []string{"fr", "tlh"}); err == nil || !strings.Contains(err.Error(), "tlh") {
		t.Errorf("unknown language: %v", err)
	}
	if _, err := Missing(dir, DefaultLanguages); err != nil {
		t.Errorf("default languages: %v", err)
	}
	// Without the shared models, a language alone is not an install.
	e := &Engine{Dir: dir}
	for i, name := range []string{"ar.tzf.gz", "tinylid.bin.gz", "silero_vad.onnx.gz"} {
		if e.Installed() {
			t.Errorf("installed with %d files", i)
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !e.Installed() || names(installedPacks(dir)) != "ar" {
		t.Errorf("installed packs: %q", names(installedPacks(dir)))
	}
}

func tone(t *testing.T) []byte {
	t.Helper()
	ogg, err := os.ReadFile("../media/testdata/tone.ogg")
	if err != nil {
		t.Fatal(err)
	}
	return ogg
}

// TestDamagedModels runs the real module, with models it must refuse.
func TestDamagedModels(t *testing.T) {
	if !Supported() {
		t.Skip("no models on this processor")
	}
	ctx := context.Background()
	e := &Engine{Dir: t.TempDir()}
	if _, err := e.Transcribe(ctx, tone(t)); err != ErrNotInstalled {
		t.Errorf("nothing installed: %v", err)
	}
	for _, p := range []Pack{vadPack, lidPack, {Name: "ar"}} {
		if err := os.WriteFile(filepath.Join(e.Dir, p.file()), gz(t, strings.Repeat("not a model ", 100)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.Transcribe(ctx, []byte("ID3 an mp3")); err == nil {
		t.Error("an mp3 was accepted")
	}
	if _, err := e.Transcribe(ctx, tone(t)); err == nil || !strings.Contains(err.Error(), "voice-setup") {
		t.Errorf("damaged models: %v", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.Transcribe(stopped, tone(t)); err == nil {
		t.Error("a cancelled transcription went on")
	}
}

// The Claude Desktop extension lives in a folder with spaces in its name.
func TestQuoted(t *testing.T) {
	for _, c := range []struct{ goos, path, want string }{
		{"linux", "/usr/bin/askmywa", "/usr/bin/askmywa"},
		{"darwin", "/Library/Application Support/askmywa", `"/Library/Application Support/askmywa"`},
		{"windows", `C:\Claude Extensions\askmywa.exe`, `& "C:\Claude Extensions\askmywa.exe"`},
	} {
		if got := quoted(c.goos, c.path); got != c.want {
			t.Errorf("quoted(%q, %q) = %s, want %s", c.goos, c.path, got, c.want)
		}
	}
}
