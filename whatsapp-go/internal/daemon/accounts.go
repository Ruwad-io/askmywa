package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"askmywa/internal/config"
	"askmywa/internal/httpdoor"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"rsc.io/qr"
)

// claimTTL bounds how long a number seen before pairing stays held while the
// pairing finishes. The number is written to disk only once pairing succeeds.
const claimTTL = 2 * time.Minute

type account struct {
	id       string
	daemon   *Daemon
	path     string // file holding the number this account is bound to
	identity string // number bound on disk
	claim    string // number seen before pairing, not confirmed yet
	claimEnd time.Time
	pairing  httpdoor.PairState
	running  bool
	paired   bool
	revoked  bool
	deleting bool
	// ctx stops this account's QR pairing, reconnect loop and webhook queue.
	ctx    context.Context
	cancel context.CancelFunc
	work   sync.WaitGroup
}

func (e *account) log() *slog.Logger {
	if e.id == "primary" {
		return e.daemon.log.With("account", e.id)
	}
	return e.daemon.log // named accounts already carry their id
}

// The original account keeps the exact data directory, device keys and socket
// used before the HTTP API supported multiple numbers.
type accounts struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup
	root    *Daemon
	byID    map[string]*account
	// broken holds accounts whose folder could not be opened, with the number
	// they were bound to, so that no other account can claim it meanwhile.
	broken map[string]string
	// connectQR prepares the QR channel and connects; tests replace it.
	connectQR func(qrCtx, connCtx context.Context, d *Daemon) (<-chan whatsmeow.QRChannelItem, error)
	now       func() time.Time
}

func openAccounts(ctx context.Context, root *Daemon) (*accounts, error) {
	ctx, cancel := context.WithCancel(ctx)
	a := &accounts{ctx: ctx, cancel: cancel, root: root, byID: make(map[string]*account),
		broken: make(map[string]string), connectQR: connectForQR, now: time.Now}
	if err := a.register("primary", root); err != nil {
		cancel()
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(root.opts.Paths.DataDir, "accounts"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		cancel()
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "primary" || !httpdoor.ValidAccountID(entry.Name()) {
			continue
		}
		// One unreadable account must not stop the others or the original one.
		if _, err := a.load(entry.Name()); err != nil {
			a.broken[entry.Name()] = a.savedIdentity(entry.Name())
			a.root.log.Error("named account skipped: its folder could not be opened", "account", entry.Name(), "error", err)
		}
	}
	// Restore clients only after the complete registry exists.
	for id, entry := range a.byID {
		if id != "primary" && entry.daemon.cli.Store.ID != nil {
			a.spawn(entry, func() {
				for entry.ctx.Err() == nil {
					if err := entry.daemon.cli.ConnectContext(entry.ctx); err == nil {
						return
					}
					entry.log().Warn("account reconnect failed; retrying")
					select {
					case <-entry.ctx.Done():
						return
					case <-time.After(15 * time.Second):
					}
				}
			})
		}
	}
	return a, nil
}

// spawn runs fn as a worker of entry, so that Delete and close can wait for it.
func (a *accounts) spawn(entry *account, fn func()) {
	entry.work.Add(1)
	a.workers.Go(func() {
		defer entry.work.Done()
		fn()
	})
}

func (a *accounts) register(id string, d *Daemon) error {
	path := filepath.Join(d.opts.Paths.DataDir, "account-identity")
	saved, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	identity := strings.TrimSpace(string(saved))
	if user := d.cli.Store.GetJID().User; user != "" {
		// The original account may change numbers: its session is the reference.
		if identity != "" && identity != user && id != "primary" {
			return errors.New("stored account identity mismatch")
		}
		if string(saved) != user {
			if err := os.WriteFile(path, []byte(user), 0600); err != nil {
				return err
			}
		}
		identity = user
	}
	ctx, cancel := context.WithCancel(a.ctx)
	entry := &account{id: id, daemon: d, path: path, identity: identity, paired: d.cli.Store.ID != nil, ctx: ctx, cancel: cancel}
	d.cli.AddEventHandler(func(evt any) { a.onEvent(entry, evt) })
	a.byID[id] = entry
	d.cli.PrePairCallback = func(jid types.JID, _, _ string) bool { return a.prePair(entry, jid) }
	return nil
}

func (a *accounts) onEvent(entry *account, evt any) {
	switch v := evt.(type) {
	case *events.PairSuccess:
		a.mu.Lock()
		defer a.mu.Unlock()
		entry.paired, entry.revoked = true, false
		a.bind(entry, v.ID.User)
	case *events.Connected:
		a.mu.Lock()
		defer a.mu.Unlock()
		entry.paired, entry.revoked = true, false
		a.bind(entry, entry.daemon.cli.Store.GetJID().User)
	case *events.LoggedOut:
		a.mu.Lock()
		defer a.mu.Unlock()
		entry.paired, entry.revoked = false, true
	}
}

// bind records the number a successful pairing confirmed. Call with a.mu held.
func (a *accounts) bind(entry *account, user string) {
	if user == "" {
		return
	}
	entry.claim = ""
	if entry.identity == user {
		return
	}
	if err := os.WriteFile(entry.path, []byte(user), 0600); err != nil {
		// The session store still holds the number: the next start writes it.
		entry.log().Error("account identity could not be saved", "error", err)
	}
	entry.identity = user
}

// prePair accepts a pairing only for a number no other account holds. A named
// account stays bound to its first number; the original one may move to a
// free number. The refusal reaches the owner as "failed"; its cause is logged
// here, without the number.
func (a *accounts) prePair(entry *account, jid types.JID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case jid.User == "":
		return false
	case entry.id != "primary" && entry.identity != "" && entry.identity != jid.User:
		entry.log().Warn("pairing refused: this account is bound to another number")
		return false
	case a.heldByOther(entry.id, jid.User):
		entry.log().Warn("pairing refused: another account holds this number")
		return false
	}
	entry.claim, entry.claimEnd = jid.User, a.now().Add(claimTTL)
	return true
}

// heldByOther reports whether an account other than id holds or is pairing
// the number user. Call with a.mu held.
func (a *accounts) heldByOther(id, user string) bool {
	now := a.now()
	for key, other := range a.byID {
		if key != id && (other.identity == user || (other.claim == user && now.Before(other.claimEnd))) {
			return true
		}
	}
	for _, held := range a.broken {
		if held == user {
			return true
		}
	}
	return false
}

// savedIdentity reads the number an account folder is bound to, or "".
func (a *accounts) savedIdentity(id string) string {
	saved, _ := os.ReadFile(filepath.Join(a.accountDir(id), "account-identity"))
	return strings.TrimSpace(string(saved))
}

func (a *accounts) accountDir(id string) string {
	return filepath.Join(a.root.opts.Paths.DataDir, "accounts", id)
}

func (a *accounts) load(id string) (*account, error) {
	opts := a.root.opts
	opts.Log = a.root.log.With("account", id)
	opts.AccountID, opts.LegacyStore, opts.HTTP = id, "", nil
	opts.Paths = config.FromDataDir(a.accountDir(id))
	d, err := Prepare(a.ctx, opts)
	if err != nil {
		return nil, err
	}
	if err := a.register(id, d); err != nil {
		d.Close()
		return nil, err
	}
	entry := a.byID[id]
	d.startEvents(entry.ctx)
	return entry, nil
}

func (a *accounts) close() {
	// Synchronize cancellation with Pair registering its worker.
	a.mu.Lock()
	a.cancel()
	var named []*account
	for id, entry := range a.byID {
		if id != "primary" {
			named = append(named, entry)
		}
	}
	a.mu.Unlock()
	a.workers.Wait()
	for _, entry := range named {
		entry.daemon.cli.Disconnect()
		entry.daemon.Close()
	}
}

func (a *accounts) Lookup(id string) (httpdoor.Handler, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	item, ok := a.byID[id]
	if !ok || item.deleting {
		return nil, false
	}
	return item.daemon, true
}

// Delete unlinks a named account from WhatsApp, then erases its folder and
// frees its number. unlinked is false when the account was paired but could
// not reach WhatsApp: the phone still lists the device until the owner
// removes it. Deleting an unknown account succeeds.
func (a *accounts) Delete(id string) (unlinked bool, err error) {
	if id == "primary" {
		return false, httpdoor.ErrOriginalAccount
	}
	if !httpdoor.ValidAccountID(id) {
		return false, errors.New("invalid account id")
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return false, errors.New("account unavailable")
	}
	entry := a.byID[id]
	if entry == nil {
		// Under the lock, so that a pairing cannot create this folder meanwhile.
		defer a.mu.Unlock()
		if err := os.RemoveAll(a.accountDir(id)); err != nil {
			return false, err
		}
		delete(a.broken, id)
		return true, nil
	}
	if entry.deleting {
		a.mu.Unlock()
		return false, errors.New("deletion already in progress")
	}
	entry.deleting = true
	a.mu.Unlock()

	d := entry.daemon
	unlinked = d.cli.Store.ID == nil
	if !unlinked && d.cli.IsConnected() {
		ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
		if err := d.cli.Logout(ctx); err != nil {
			entry.log().Warn("account deleted without unlinking: remove the device in WhatsApp", "error", err)
		} else {
			unlinked = true
		}
		cancel()
	}
	entry.cancel()
	entry.work.Wait()
	d.cli.Disconnect()
	d.Close()
	removeErr := os.RemoveAll(a.accountDir(id))

	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byID, id)
	if removeErr != nil {
		// Skipped at the next start; a new DELETE finishes the job.
		a.broken[id] = entry.identity
		return unlinked, removeErr
	}
	entry.log().Info("account deleted", "unlinked", unlinked)
	return unlinked, nil
}

func (a *accounts) Pair(id string, start bool) (httpdoor.PairState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, bad := a.broken[id]; bad || !httpdoor.ValidAccountID(id) || a.ctx.Err() != nil {
		return httpdoor.PairState{}, errors.New("account unavailable")
	}
	entry := a.byID[id]
	if entry != nil && entry.deleting {
		return httpdoor.PairState{}, errors.New("account unavailable")
	}
	if entry == nil {
		if !start {
			return httpdoor.PairState{State: "idle"}, nil
		}
		var err error
		entry, err = a.load(id)
		if err != nil {
			return httpdoor.PairState{}, err
		}
	}
	d := entry.daemon
	if entry.identity != "" && d.cli.IsLoggedIn() {
		return httpdoor.PairState{State: "connected", Phone: "+" + entry.identity}, nil
	}
	// A poll after a logout must not keep reporting the last pairing result.
	if entry.revoked && !entry.running {
		return httpdoor.PairState{State: "revoked"}, nil
	}
	if entry.paired {
		return httpdoor.PairState{State: "offline"}, nil
	}
	if !entry.running && start {
		d.mu.Lock()
		if d.pair.active {
			d.mu.Unlock()
			return httpdoor.PairState{}, errors.New("phone pairing already in progress")
		}
		d.qrPairActive = true
		d.mu.Unlock()
		entry.running = true
		entry.pairing = httpdoor.PairState{State: "starting"}
		a.spawn(entry, func() { a.runQR(entry) })
	}
	state := entry.pairing
	if state.State == "" {
		state.State = "idle"
	}
	if state.ExpiresAt != nil && !a.now().Before(*state.ExpiresAt) {
		return httpdoor.PairState{State: "starting"}, nil
	}
	return state, nil
}

func connectForQR(qrCtx, connCtx context.Context, d *Daemon) (<-chan whatsmeow.QRChannelItem, error) {
	channel, err := d.cli.GetQRChannel(qrCtx)
	if err != nil {
		return nil, err
	}
	if err := d.cli.ConnectContext(connCtx); err != nil {
		return nil, err
	}
	return channel, nil
}

func (a *accounts) runQR(entry *account) {
	final := "failed"
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		entry.daemon.mu.Lock()
		entry.daemon.qrPairActive = false
		entry.daemon.mu.Unlock()
		entry.running = false
		entry.pairing = httpdoor.PairState{State: final}
		if final != "offline" {
			entry.claim = "" // an unfinished pairing holds no number
		}
	}()
	ctx, cancel := context.WithTimeout(entry.ctx, 3*time.Minute)
	defer cancel()
	cli := entry.daemon.cli
	channel, err := a.connectQR(ctx, entry.ctx, entry.daemon)
	if err != nil {
		entry.log().Warn("QR pairing could not start", "error", err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			cli.Disconnect()
			final = "expired"
			return
		case item, ok := <-channel:
			if !ok {
				return
			}
			switch item.Event {
			case "code":
				code, err := qr.Encode(item.Code, qr.M)
				if err != nil {
					return
				}
				expires := a.now().Add(item.Timeout)
				a.mu.Lock()
				entry.pairing = httpdoor.PairState{State: "qr", QR: code.PNG(), ExpiresAt: &expires}
				a.mu.Unlock()
			case "success":
				entry.log().Info("WhatsApp QR pairing accepted")
				final = "offline"
				return
			case "timeout":
				final = "expired"
				return
			default:
				entry.log().Warn("QR pairing ended", "event", item.Event)
				return
			}
		}
	}
}
