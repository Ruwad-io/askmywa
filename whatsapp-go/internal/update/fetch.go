package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"askmywa/internal/config"
)

const (
	maxManifest = 1 << 20   // bytes of update.json read
	maxArchive  = 200 << 20 // bytes of an archive accepted
	maxProgram  = 500 << 20 // bytes unpacked
)

// find returns the newest release when it is newer than the running
// version and usable here, or nil.
func (u *Updater) find(ctx context.Context) (*Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	body, err := get(ctx, manifestURL)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxManifest))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", ManifestName, err)
	}
	m, err := Open(raw)
	if err != nil {
		return nil, err
	}
	if !Newer(m.Version, u.Version) || slices.Contains(u.State().Refused, m.Version) {
		return nil, nil
	}
	if _, ok := m.Files[Platform()]; !ok {
		return nil, fmt.Errorf("release %s has no file for %s", m.Version, Platform())
	}
	return &m, nil
}

func get(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", config.AppName)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

// install downloads, checks, unpacks and tries out the program of m.
// Nothing uses it until activate.
func (u *Updater) install(ctx context.Context, m *Manifest) error {
	f := m.Files[Platform()]
	if f.Size <= 0 || f.Size > maxArchive {
		return fmt.Errorf("the archive size in the manifest is wrong (%d bytes)", f.Size)
	}
	if err := os.MkdirAll(u.Dir, 0o700); err != nil {
		return err
	}
	archive := filepath.Join(u.Dir, "download.tmp")
	defer os.Remove(archive)
	if err := download(ctx, f, archive); err != nil {
		return err
	}
	dir := filepath.Join(u.Dir, m.Version)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	err := unpack(archive, dir, runtime.GOOS)
	if err == nil {
		err = tryOut(ctx, u.program(m.Version), m.Version)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
	}
	return err
}

func download(ctx context.Context, f File, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	body, err := get(ctx, f.URL)
	if err != nil {
		return err
	}
	defer body.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(body, f.Size+1))
	if err = errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("download %s: %w", f.URL, err)
	}
	if n != f.Size || hex.EncodeToString(sum.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("%s is not the file the release was signed with", f.URL)
	}
	return nil
}

// unpack writes the program found in a release archive to dir: the
// askmywa file, or the whole askmywa.app on macOS. The archive's other
// files (README, licences) and its top folder are left out.
func unpack(archive, dir, goos string) error {
	top, _, _ := strings.Cut(filepath.ToSlash(programIn(goos)), "/")
	found := false
	left := int64(maxProgram)
	write := func(name string, mode fs.FileMode, r io.Reader) error {
		_, name, _ = strings.Cut(name, "/") // askmywa-X.Y.Z-os-arch/
		if first, _, _ := strings.Cut(name, "/"); first != top || mode.IsDir() {
			return nil
		}
		if !mode.IsRegular() || !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("unexpected entry %q in the archive", name)
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600|mode.Perm()&0o100)
		if err != nil {
			return err
		}
		n, err := io.Copy(out, io.LimitReader(r, left+1))
		if left -= n; left < 0 {
			err = errors.Join(err, errors.New("the archive is too large"))
		}
		found = found || filepath.FromSlash(name) == programIn(goos)
		return errors.Join(err, out.Close())
	}
	var err error
	if goos == "windows" {
		err = eachZip(archive, write)
	} else {
		err = eachTar(archive, write)
	}
	if err == nil && !found {
		err = errors.New("the archive has no askmywa program")
	}
	if err != nil {
		return fmt.Errorf("unpack the update: %w", err)
	}
	return nil
}

type writeFunc func(name string, mode fs.FileMode, r io.Reader) error

func eachTar(archive string, write writeFunc) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(bufio.NewReader(f))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := write(h.Name, h.FileInfo().Mode(), tr); err != nil {
			return err
		}
	}
}

func eachZip(archive string, write writeFunc) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			return err
		}
		err = write(f.Name, f.Mode(), r)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// tryOut runs the new program away from the user's data: it must give its
// version and answer an MCP client.
func tryOut(ctx context.Context, program, version string) error {
	// An antivirus may scan the file first.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := command(ctx, program, "version").Output()
	if err != nil {
		return fmt.Errorf("the new version does not run on this computer: %w", err)
	}
	if first, _, _ := strings.Cut(string(out), "\n"); strings.TrimSpace(first) != "askmywa "+version {
		return fmt.Errorf("the new version calls itself %q, not %s", strings.TrimSpace(string(out)), version)
	}
	empty, err := os.MkdirTemp("", "askmywa")
	if err != nil {
		return err
	}
	defer os.RemoveAll(empty)
	cmd := command(ctx, program, "serve", "--data-dir", empty, "--send-root", empty)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	answers, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_, _ = io.WriteString(in, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"askmywa update","version":"1"}}}`+"\n")
	line, _ := bufio.NewReader(answers).ReadBytes('\n')
	_ = in.Close()
	_ = cmd.Wait()
	if !bytes.Contains(line, []byte(`"serverInfo"`)) {
		return errors.New("the new version does not answer MCP clients")
	}
	return nil
}

// command prepares a run of the new program as itself: the variable keeps
// it from handing over to yet another version.
func command(ctx context.Context, program string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env = append(os.Environ(), config.ProgramEnv+"="+config.Program())
	hideWindow(cmd)
	return cmd
}
