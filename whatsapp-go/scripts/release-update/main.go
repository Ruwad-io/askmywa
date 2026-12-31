// Command release-update makes the file askmywa updates itself from.
//
//	go run ./scripts/release-update sign VERSION DIST
//	    Write DIST/update.json for the archives in DIST, signed with the
//	    private key in $UPDATE_SIGNING_KEY. Run by scripts/build-release.sh.
//	go run ./scripts/release-update keys
//	    Make the two signing keys, once. See RELEASING.md.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"askmywa/internal/update"
)

const (
	repo   = "Ruwad-io/askmywa"
	secret = "UPDATE_SIGNING_KEY"
)

var archives = map[string]string{ // by platform, see update.Platform
	"darwin-arm64": "tar.gz", "darwin-amd64": "tar.gz",
	"linux-amd64": "tar.gz", "linux-arm64": "tar.gz", "linux-armv7": "tar.gz",
	"windows-amd64": "zip", "windows-arm64": "zip",
}

func main() {
	var err error
	switch args := os.Args[1:]; {
	case len(args) == 3 && args[0] == "sign":
		err = sign(args[1], args[2])
	case len(args) == 1 && args[0] == "keys":
		err = keys()
	default:
		err = errors.New("usage: release-update sign VERSION DIST | release-update keys")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func sign(version, dist string) error {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv(secret)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("$" + secret + " is not a key made by release-update keys")
	}
	m := update.Manifest{Version: version, Files: map[string]update.File{}}
	for platform, ext := range archives {
		name := fmt.Sprintf("askmywa-%s-%s.%s", version, platform, ext)
		data, err := os.ReadFile(filepath.Join(dist, name))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		m.Files[platform] = update.File{
			URL:    fmt.Sprintf("https://github.com/%s/releases/download/v%s/%s", repo, version, name),
			SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		}
	}
	out, err := update.Sign(m, ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return err
	}
	// The programs of this release would refuse it: better to stop here.
	if _, err := update.Open(out); err != nil {
		return fmt.Errorf("signed with $%s: %w", secret, err)
	}
	return os.WriteFile(filepath.Join(dist, update.ManifestName), out, 0o644)
}

// keys makes the key of the release workflow, stored as a GitHub secret
// without being shown, and a spare one saved in the home folder.
func keys() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	spare := filepath.Join(home, "askmywa-spare-update-key.txt")
	if _, err := os.Stat(spare); err == nil {
		return fmt.Errorf("%s already exists: the keys were made before", spare)
	}
	pub1, key1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	pub2, key2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	b64 := base64.StdEncoding.EncodeToString
	if err := os.WriteFile(spare, []byte(b64(key2.Seed())+"\n"), 0o600); err != nil {
		return err
	}
	cmd := exec.Command("gh", "secret", "set", secret, "--repo", repo)
	cmd.Stdin = bytes.NewReader([]byte(b64(key1.Seed())))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(spare)
		return fmt.Errorf("gh secret set: %w (is gh installed and logged in?)", err)
	}
	fmt.Printf(`
The release key is stored in the GitHub secret %s.
The spare key is in %s:
move it to a password manager, then delete the file.

Public keys, to put in internal/update/manifest.go:
%s,%s
`, secret, spare, b64(pub1), b64(pub2))
	return nil
}
