package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
)

// publicKeys are the Ed25519 keys a release may be signed with, in base64,
// separated by commas: the one the release workflow uses, then a spare kept
// offline in case the first is lost or leaked. A build where it is empty
// never updates itself. See RELEASING.md.
var publicKeys = "M2bYK0EXb5vtVPlt9s51WtfAv2ISsevM8n9Xvs+4p3A=,sNViybgxW2u6J4muJE8opqYvhGKFnvpNbV9rmYEJI6M="

// manifestURL always serves the manifest of the newest release.
var manifestURL = "https://github.com/Ruwad-io/askmywa/releases/latest/download/" + ManifestName

// ManifestName is the release file that describes the update.
const ManifestName = "update.json"

// Manifest says which files make up a release.
type Manifest struct {
	Version string          `json:"version"`
	Files   map[string]File `json:"files"` // by platform, see Platform
}

// File is the archive of one platform.
type File struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// signed is the content of update.json: the manifest as text, and the
// signature of exactly these bytes.
type signed struct {
	Manifest  string `json:"manifest"`
	Signature string `json:"signature"`
}

// Platform names the archive of this system, as in the release file names.
func Platform() string { return platform(runtime.GOOS, runtime.GOARCH) }

func platform(goos, goarch string) string {
	if goarch == "arm" {
		goarch = "armv7"
	}
	return goos + "-" + goarch
}

// Sign returns update.json for m.
func Sign(m Manifest, key ed25519.PrivateKey) ([]byte, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(signed{Manifest: string(raw),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw))}, "", "  ")
}

// Open checks the signature of update.json and returns its manifest.
func Open(data []byte) (Manifest, error) {
	var s signed
	var m Manifest
	if err := json.Unmarshal(data, &s); err != nil {
		return m, fmt.Errorf("read %s: %w", ManifestName, err)
	}
	sig, err := base64.StdEncoding.DecodeString(s.Signature)
	if err != nil {
		return m, fmt.Errorf("read the signature: %w", err)
	}
	keys, err := trusted()
	if err != nil {
		return m, err
	}
	for _, key := range keys {
		if ed25519.Verify(key, []byte(s.Manifest), sig) {
			if err := json.Unmarshal([]byte(s.Manifest), &m); err != nil {
				return Manifest{}, fmt.Errorf("read the signed manifest: %w", err)
			}
			if !Released(m.Version) {
				return Manifest{}, fmt.Errorf("the signed manifest has no valid version (%q)", m.Version)
			}
			return m, nil
		}
	}
	return m, errors.New("the update is not signed with a key askmywa trusts")
}

// HasKeys reports whether this program trusts any signing key.
func HasKeys() bool { return publicKeys != "" }

func trusted() ([]ed25519.PublicKey, error) {
	var keys []ed25519.PublicKey
	for _, k := range strings.Split(publicKeys, ",") {
		if k = strings.TrimSpace(k); k == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(k)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid update key %q", k)
		}
		keys = append(keys, raw)
	}
	return keys, nil
}
