package transcribe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultLanguages are installed when the user names none.
var DefaultLanguages = []string{"fr", "ar", "en"}

// Languages returns every language code Install accepts.
func Languages() []string {
	var all []string
	for _, p := range packs {
		all = append(all, p.Languages()...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// Missing returns what is left to download in dir to read these languages.
func Missing(dir string, languages []string) ([]Pack, error) {
	if !Supported() {
		return nil, errors.New("voice note transcription needs a 64-bit computer")
	}
	want := []Pack{vadPack, lidPack}
	for _, lang := range languages {
		p, ok := packFor(packs, strings.TrimSpace(lang))
		if !ok {
			return nil, unknownLanguage(lang)
		}
		if !slices.Contains(want, p) {
			want = append(want, p)
		}
	}
	return slices.DeleteFunc(want, func(p Pack) bool {
		st, err := os.Stat(filepath.Join(dir, p.file()))
		return err == nil && st.Size() == p.Size
	}), nil
}

func unknownLanguage(lang string) error {
	return fmt.Errorf("no speech model for language %q: choose among %s", lang, strings.Join(Languages(), ", "))
}

// Install downloads packs into dir. A file takes its name only once its
// SHA-256 is right, so an interrupted install is never mistaken for a
// complete one and the next run carries on from it.
func Install(ctx context.Context, dir string, wanted []Pack, done func(Pack)) error {
	return install(ctx, http.DefaultClient, modelsURL, dir, wanted, done)
}

func install(ctx context.Context, client *http.Client, base, dir string, wanted []Pack, done func(Pack)) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, p := range wanted {
		if err := fetch(ctx, client, base+p.file(), dir, p); err != nil {
			return fmt.Errorf("download the %s model: %w", p.Name, err)
		}
		if done != nil {
			done(p)
		}
	}
	return nil
}

func fetch(ctx context.Context, client *http.Client, url, dir string, p Pack) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s", resp.Status)
	}
	tmp, err := os.CreateTemp(dir, "download-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	sum := sha256.New()
	// One byte more than expected is enough to fail the check.
	_, err = io.Copy(io.MultiWriter(tmp, sum), io.LimitReader(resp.Body, p.Size+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != p.SHA256 {
		return fmt.Errorf("the file received is not the expected one (SHA-256 %s, expected %s)", got, p.SHA256)
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, p.file()))
}
