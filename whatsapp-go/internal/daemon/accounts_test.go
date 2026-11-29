package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"askmywa/internal/config"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestAccountRegistryRestoresOriginalAndIsolatedIdentities(t *testing.T) {
	const id = "22222222-1111-4111-8111-111111111111"
	opts := Options{Paths: config.FromDataDir(t.TempDir()), SendOnly: true}
	ctx := context.Background()
	root, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an installation already paired before the registry existed.
	jid := types.NewJID("33600000001", types.DefaultUserServer)
	device := root.cli.Store
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	originalPublicKey := *device.IdentityKey.Pub
	root.Close()
	root, err = Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if root.cli.Store.GetJID() != jid || *root.cli.Store.IdentityKey.Pub != originalPublicKey {
		t.Fatal("original linked device was replaced")
	}
	registry, err := openAccounts(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	extra, err := registry.load(id)
	if err != nil {
		t.Fatal(err)
	}
	if extra.daemon.opts.Paths.SessionDB == root.opts.Paths.SessionDB {
		t.Fatal("shared session database")
	}
	primaryPhone := types.NewJID("33600000001", types.DefaultUserServer)
	otherPhone := types.NewJID("33600000002", types.DefaultUserServer)
	if !root.cli.PrePairCallback(primaryPhone, "", "") || extra.daemon.cli.PrePairCallback(primaryPhone, "", "") || !extra.daemon.cli.PrePairCallback(otherPhone, "", "") {
		t.Fatal("account identity collision")
	}
	// The number is bound only once WhatsApp confirms the pairing.
	extra.daemon.cli.DangerousInternals().DispatchEvent(&events.PairSuccess{ID: otherPhone})
	registry.close()
	root.Close()
	root, err = Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	registry, err = openAccounts(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	if registry.byID["primary"].daemon != root || registry.byID[id].identity != otherPhone.User || registry.byID["primary"].identity != primaryPhone.User {
		t.Fatal("lost identity after restart")
	}
	if registry.byID[id].daemon.cli.PrePairCallback(primaryPhone, "", "") {
		t.Fatal("a bound account changed numbers")
	}
}

func pairedRoot(t *testing.T, opts Options, phone string) *Daemon {
	t.Helper()
	ctx := context.Background()
	root, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID(phone, types.DefaultUserServer)
	device := root.cli.Store
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	root.Close()
	root, err = Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestOriginalAccountMayMoveToAFreeNumber(t *testing.T) {
	const id = "22222222-1111-4111-8111-111111111111"
	opts := Options{Paths: config.FromDataDir(t.TempDir()), SendOnly: true, AccountID: "primary"}
	root := pairedRoot(t, opts, "33600000001")
	defer root.Close()
	registry, err := openAccounts(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	extra, err := registry.load(id)
	if err != nil {
		t.Fatal(err)
	}
	held := types.NewJID("33600000002", types.DefaultUserServer)
	if !extra.daemon.cli.PrePairCallback(held, "", "") {
		t.Fatal("the named account could not pair")
	}
	if root.cli.PrePairCallback(held, "", "") {
		t.Fatal("the original account took a number another account holds")
	}
	moved := types.NewJID("33600000003", types.DefaultUserServer)
	if !root.cli.PrePairCallback(moved, "", "") {
		t.Fatal("the original account cannot move to a new number")
	}
	root.cli.DangerousInternals().DispatchEvent(&events.PairSuccess{ID: moved})
	saved, err := os.ReadFile(filepath.Join(opts.Paths.DataDir, "account-identity"))
	if err != nil || string(saved) != moved.User {
		t.Fatalf("saved identity %q, %v", saved, err)
	}
}

func TestOriginalIdentityFollowsItsStoredSession(t *testing.T) {
	opts := Options{Paths: config.FromDataDir(t.TempDir()), SendOnly: true, AccountID: "primary"}
	path := filepath.Join(opts.Paths.DataDir, "account-identity")
	root := pairedRoot(t, opts, "33600000001")
	defer root.Close()
	// Left by an earlier pairing with another number.
	if err := os.WriteFile(path, []byte("33600000009\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry, err := openAccounts(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	if registry.byID["primary"].identity != "33600000001" {
		t.Fatalf("identity %q", registry.byID["primary"].identity)
	}
	if saved, _ := os.ReadFile(path); string(saved) != "33600000001" {
		t.Fatalf("saved identity %q", saved)
	}
}

func TestUnreadableAccountFolderIsSkipped(t *testing.T) {
	const broken = "33333333-1111-4111-8111-111111111111"
	const healthy = "44444444-1111-4111-8111-111111111111"
	opts := Options{Paths: config.FromDataDir(t.TempDir()), SendOnly: true, AccountID: "primary"}
	ctx := context.Background()
	root, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	registry, err := openAccounts(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.load(healthy); err != nil {
		t.Fatal(err)
	}
	registry.close()
	// A damaged session database, and an identity saved with a trailing newline.
	dir := filepath.Join(opts.Paths.DataDir, "accounts", broken)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "whatsapp.db"), []byte("not a database, not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "account-identity"), []byte("33600000002\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry, err = openAccounts(ctx, root)
	if err != nil {
		t.Fatalf("one damaged account stopped the registry: %v", err)
	}
	defer registry.close()
	if _, ok := registry.Lookup(healthy); !ok {
		t.Fatal("a healthy account was lost")
	}
	if _, ok := registry.Lookup(broken); ok {
		t.Fatal("a damaged account is served")
	}
	if _, err := registry.Pair(broken, true); err == nil {
		t.Fatal("a damaged account can pair")
	}
	if root.cli.PrePairCallback(types.NewJID("33600000002", types.DefaultUserServer), "", "") {
		t.Fatal("the damaged account's number was given away")
	}
	if _, err := registry.Delete(broken); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the damaged folder was kept")
	}
	if !root.cli.PrePairCallback(types.NewJID("33600000002", types.DefaultUserServer), "", "") {
		t.Fatal("a deleted account kept its number")
	}
}

func TestOnlyNamedAccountsHideProtocolDetails(t *testing.T) {
	const id = "55555555-1111-4111-8111-111111111111"
	opts := Options{Paths: config.FromDataDir(t.TempDir()), SendOnly: true, AccountID: "primary"}
	ctx := context.Background()
	root, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, ok := root.cli.Log.(*slogAdapter); !ok {
		t.Fatalf("original account log %T", root.cli.Log)
	}
	registry, err := openAccounts(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.close()
	extra, err := registry.load(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := extra.daemon.cli.Log.(*accountLogger); !ok {
		t.Fatalf("named account log %T", extra.daemon.cli.Log)
	}
	var out bytes.Buffer
	l := &accountLogger{log: slog.New(slog.NewTextHandler(&out, nil)).With("account", id)}
	l.Errorf("pairing failed: %v", "2@SECRET-REF")
	l.Debugf("frame %s", "2@SECRET-REF")
	if got := out.String(); strings.Contains(got, "SECRET") || !strings.Contains(got, "pairing failed: %v") || !strings.Contains(got, id) {
		t.Fatalf("log %q", got)
	}
}

func TestDebugLogNeverHoldsAQRCode(t *testing.T) {
	var out bytes.Buffer
	log := newWALogger(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), "whatsmeow")
	log.Sub("QRChannel").Debugf("Emitting QR code %s", "2@SECRET-REF")
	log.Sub("Client").Debugf("visible %s", "detail")
	if got := out.String(); strings.Contains(got, "SECRET") || !strings.Contains(got, "visible detail") {
		t.Fatalf("log %q", got)
	}
}
