package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"askmywa/internal/config"
	"askmywa/internal/httpdoor"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	pairID  = "66666666-1111-4111-8111-111111111111"
	otherID = "77777777-1111-4111-8111-111111111111"
)

func newTestRegistry(t *testing.T) (*accounts, Options) {
	t.Helper()
	opts := Options{Paths: config.FromDataDir(t.TempDir()), SendOnly: true, AccountID: "primary"}
	ctx := context.Background()
	root, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Close)
	registry, err := openAccounts(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(registry.close)
	return registry, opts
}

// fakeQR replaces the WhatsApp connection with a channel the test drives.
func fakeQR(registry *accounts) chan whatsmeow.QRChannelItem {
	channel := make(chan whatsmeow.QRChannelItem)
	registry.connectQR = func(context.Context, context.Context, *Daemon) (<-chan whatsmeow.QRChannelItem, error) {
		return channel, nil
	}
	return channel
}

func waitState(t *testing.T, registry *accounts, id, want string) httpdoor.PairState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		state, err := registry.Pair(id, false)
		if err == nil && state.State == want {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %q (%v), want %q", state.State, err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func phone(user string) types.JID { return types.NewJID(user, types.DefaultUserServer) }

func TestQRPairingReportsEachState(t *testing.T) {
	registry, _ := newTestRegistry(t)
	channel := fakeQR(registry)
	if state, err := registry.Pair(pairID, true); err != nil || state.State != "starting" {
		t.Fatalf("start: %+v %v", state, err)
	}
	channel <- whatsmeow.QRChannelItem{Event: "code", Code: "2@ref,noise,identity,adv", Timeout: 20 * time.Second}
	state := waitState(t, registry, pairID, "qr")
	if !bytes.HasPrefix(state.QR, []byte("\x89PNG")) || state.ExpiresAt == nil {
		t.Fatalf("qr state %+v", state)
	}
	channel <- whatsmeow.QRChannelItem{Event: "success"}
	waitState(t, registry, pairID, "offline")
	d := registry.byID[pairID].daemon
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.qrPairActive {
		t.Fatal("phone pairing still blocked after the QR pairing")
	}
}

func TestQRPairingThatEndsEarlyIsReported(t *testing.T) {
	registry, _ := newTestRegistry(t)
	channel := fakeQR(registry)
	if _, err := registry.Pair(pairID, true); err != nil {
		t.Fatal(err)
	}
	close(channel)
	waitState(t, registry, pairID, "failed")
}

func TestUnfinishedQRPairingFreesTheNumber(t *testing.T) {
	registry, opts := newTestRegistry(t)
	channel := fakeQR(registry)
	other, err := registry.load(otherID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Pair(pairID, true); err != nil {
		t.Fatal(err)
	}
	pairing := registry.byID[pairID]
	if !pairing.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("pairing refused")
	}
	if other.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("a number being paired was given to another account")
	}
	if _, err := os.Stat(filepath.Join(opts.Paths.DataDir, "accounts", pairID, "account-identity")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the number was saved before WhatsApp confirmed the pairing")
	}
	channel <- whatsmeow.QRChannelItem{Event: "timeout"}
	waitState(t, registry, pairID, "expired")
	if !other.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("an unfinished pairing kept the number")
	}
}

func TestPairSuccessBindsTheNumber(t *testing.T) {
	registry, opts := newTestRegistry(t)
	first, err := registry.load(pairID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.load(otherID)
	if err != nil {
		t.Fatal(err)
	}
	if !first.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("pairing refused")
	}
	first.daemon.cli.DangerousInternals().DispatchEvent(&events.PairSuccess{ID: phone("33600000002")})
	saved, err := os.ReadFile(filepath.Join(opts.Paths.DataDir, "accounts", pairID, "account-identity"))
	if err != nil || string(saved) != "33600000002" {
		t.Fatalf("saved identity %q, %v", saved, err)
	}
	if second.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("a bound number was given to another account")
	}
}

func TestPairingClaimExpires(t *testing.T) {
	registry, _ := newTestRegistry(t)
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	registry.now = func() time.Time { return now }
	first, err := registry.load(pairID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.load(otherID)
	if err != nil {
		t.Fatal(err)
	}
	if !first.daemon.cli.PrePairCallback(phone("33600000002"), "", "") || second.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("claim not held")
	}
	now = now.Add(claimTTL + time.Second)
	if !second.daemon.cli.PrePairCallback(phone("33600000002"), "", "") {
		t.Fatal("an abandoned pairing kept the number")
	}
}

func TestPollAfterLogoutReportsRevoked(t *testing.T) {
	registry, _ := newTestRegistry(t)
	channel := fakeQR(registry)
	if _, err := registry.Pair(pairID, true); err != nil {
		t.Fatal(err)
	}
	channel <- whatsmeow.QRChannelItem{Event: "success"}
	waitState(t, registry, pairID, "offline")
	registry.byID[pairID].daemon.cli.DangerousInternals().DispatchEvent(&events.LoggedOut{})
	if state, err := registry.Pair(pairID, false); err != nil || state.State != "revoked" {
		t.Fatalf("poll after logout: %+v %v", state, err)
	}
}

func TestDeleteNamedAccount(t *testing.T) {
	registry, opts := newTestRegistry(t)
	first, err := registry.load(pairID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.load(otherID)
	if err != nil {
		t.Fatal(err)
	}
	number := phone("33600000002")
	if !first.daemon.cli.PrePairCallback(number, "", "") {
		t.Fatal("pairing refused")
	}
	first.daemon.cli.DangerousInternals().DispatchEvent(&events.PairSuccess{ID: number})
	// Paired but offline: WhatsApp cannot be told, the phone keeps the device.
	first.daemon.cli.Store.ID = &number
	unlinked, err := registry.Delete(pairID)
	if err != nil || unlinked {
		t.Fatalf("delete: unlinked=%v %v", unlinked, err)
	}
	if _, err := os.Stat(filepath.Join(opts.Paths.DataDir, "accounts", pairID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the account folder was kept")
	}
	if _, ok := registry.Lookup(pairID); ok {
		t.Fatal("a deleted account is served")
	}
	if state, err := registry.Pair(pairID, false); err != nil || state.State != "idle" {
		t.Fatalf("poll after delete: %+v %v", state, err)
	}
	if !second.daemon.cli.PrePairCallback(number, "", "") {
		t.Fatal("a deleted account kept its number")
	}
	if _, err := registry.Delete("primary"); !errors.Is(err, httpdoor.ErrOriginalAccount) {
		t.Fatalf("original account: %v", err)
	}
	if unlinked, err := registry.Delete(pairID); err != nil || !unlinked {
		t.Fatalf("second delete: unlinked=%v %v", unlinked, err)
	}
}

func TestDeleteStopsARunningQRPairing(t *testing.T) {
	registry, _ := newTestRegistry(t)
	fakeQR(registry) // never answers
	if _, err := registry.Pair(pairID, true); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := registry.Delete(pairID)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deletion waited for the QR pairing")
	}
	if _, err := registry.Pair(pairID, false); err != nil {
		t.Fatal(err)
	}
}
