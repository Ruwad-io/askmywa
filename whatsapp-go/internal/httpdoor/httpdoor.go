// Package httpdoor is askmywa's optional HTTP door for a trusted server
// (for example Mīzān on a private network). It is off unless an address and
// a secret are given, and it does three things only: report the connection,
// give the name WhatsApp knows for one phone number, and send one text to one
// person. It never lists chats, reads messages, sends files or writes to a
// group.
package httpdoor

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MinTokenLen is the shortest secret the door accepts.
const MinTokenLen = 32

// MaxTextRunes caps one message.
const MaxTextRunes = 4000

// Handler is what the daemon gives the door.
type Handler interface {
	DoorStatus(ctx context.Context) (Status, error)
	// DoorContactName is the name WhatsApp knows for these digits ("" if none).
	DoorContactName(ctx context.Context, digits string) (string, error)
	// DoorSend sends text to the person with these digits.
	DoorSend(ctx context.Context, digits, text string) (Sent, error)
}

// Accounts selects a session before any lookup or send. Only Pair(create=true)
// may allocate a new account, using the caller's stable id as its idempotency key.
type Accounts interface {
	Lookup(id string) (Handler, bool)
	Pair(id string, start bool) (PairState, error)
	// Delete unlinks a named account, erases its folder and frees its number.
	// unlinked is false when WhatsApp could not be reached to unlink it.
	Delete(id string) (unlinked bool, err error)
}

// ErrOriginalAccount refuses to delete the original account.
var ErrOriginalAccount = errors.New("the original account cannot be deleted")

type PairState struct {
	State     string     `json:"state"`
	QR        []byte     `json:"qr,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Phone     string     `json:"phone,omitempty"`
}

var accountID = regexp.MustCompile(`^(primary|[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$`)

func ValidAccountID(id string) bool { return accountID.MatchString(id) }

// Status is the door's view of the connection.
type Status struct {
	Connected bool   `json:"connected"`
	LoggedIn  bool   `json:"logged_in"`
	SendOnly  bool   `json:"send_only"`
	Phone     string `json:"phone,omitempty"`
}

// Sent is a delivered message.
type Sent struct {
	MessageID string    `json:"message_id"`
	Timestamp time.Time `json:"timestamp"`
}

// Limits bound how much the door sends.
type Limits struct {
	PerMinute int
	PerDay    int
}

// Config configures Serve.
type Config struct {
	Accounts Accounts
	Addr     string
	Token    string
	Limits   Limits
	Log      *slog.Logger
	// Now is the clock (tests).
	Now func() time.Time
}

// Validate refuses a door that would be open or weak.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("http door: no address")
	}
	if len(c.Token) < MinTokenLen {
		return fmt.Errorf("http door: ASKMYWA_HTTP_TOKEN must hold at least %d characters", MinTokenLen)
	}
	if c.Limits.PerMinute < 1 || c.Limits.PerDay < 1 {
		return errors.New("http door: send limits must be positive")
	}
	return nil
}

// Door is the HTTP handler; Serve wraps it in a server.
type Door struct {
	cfg Config
	h   Handler

	mu      sync.Mutex
	windows map[string]*sendWindow // account id -> its recent sends
	done    map[string]doneSend    // idempotency key -> result
	pending map[string]bool
}

// sendWindow holds one number's recent sends: WhatsApp bans a number, so each
// number has its own limits.
type sendWindow struct {
	minute []time.Time
	day    []time.Time
}

type doneSend struct {
	sent      Sent
	at        time.Time
	uncertain bool
}

// New builds the door. Call Validate first.
func New(cfg Config, h Handler) *Door {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Door{cfg: cfg, h: h, windows: map[string]*sendWindow{}, done: map[string]doneSend{}, pending: map[string]bool{}}
}

// Serve listens until ctx ends.
func Serve(ctx context.Context, cfg Config, h Handler) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	door := New(cfg, h)
	srv := &http.Server{Addr: cfg.Addr, Handler: door, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 3 * time.Minute, IdleTimeout: time.Minute, MaxHeaderBytes: 8 << 10}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("http door: %w", err)
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	door.cfg.Log.Info("http door listening", "addr", ln.Addr().String(), "per_minute", cfg.Limits.PerMinute, "per_day", cfg.Limits.PerDay, "limits", "per number")
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ServeHTTP routes the three operations; everything else is 404.
func (d *Door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !d.authorized(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	path := r.URL.Path
	id := "primary"
	h := d.h
	if rest, ok := strings.CutPrefix(path, "/v1/accounts/"); ok {
		var op string
		var hasOp bool
		id, op, hasOp = strings.Cut(rest, "/")
		if !ValidAccountID(id) || d.cfg.Accounts == nil {
			writeError(w, http.StatusNotFound, "unknown account")
			return
		}
		if !hasOp {
			if r.Method != http.MethodDelete {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			unlinked, err := d.cfg.Accounts.Delete(id)
			switch {
			case errors.Is(err, ErrOriginalAccount):
				writeError(w, http.StatusBadRequest, ErrOriginalAccount.Error())
			case err != nil:
				writeError(w, http.StatusServiceUnavailable, "deletion unavailable: retry")
			default:
				writeJSON(w, http.StatusOK, map[string]bool{"deleted": true, "unlinked": unlinked})
			}
			return
		}
		if op == "pair" && (r.Method == http.MethodPost || r.Method == http.MethodGet) {
			state, err := d.cfg.Accounts.Pair(id, r.Method == http.MethodPost)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "pairing unavailable")
				return
			}
			writeJSON(w, http.StatusOK, state)
			return
		}
		h, ok = d.cfg.Accounts.Lookup(id)
		if !ok {
			writeError(w, http.StatusNotFound, "unknown account")
			return
		}
		path = "/v1/" + op
	}
	switch {
	case r.Method == http.MethodGet && path == "/v1/status":
		st, err := h.DoorStatus(r.Context())
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "status unavailable")
			return
		}
		writeJSON(w, http.StatusOK, st)
	case r.Method == http.MethodGet && path == "/v1/contact":
		digits, ok := phoneDigits(r.URL.Query().Get("phone"))
		if !ok {
			writeError(w, http.StatusBadRequest, "phone: international number, + then 8 to 15 digits")
			return
		}
		name, err := h.DoorContactName(r.Context(), digits)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "contact lookup failed")
			return
		}
		var out struct {
			Name *string `json:"name"`
		}
		if name != "" {
			out.Name = &name
		}
		writeJSON(w, http.StatusOK, out)
	case r.Method == http.MethodPost && path == "/v1/send":
		d.send(w, r, id, h)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (d *Door) authorized(r *http.Request) bool {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got := []byte(strings.TrimSpace(header[len(prefix):]))
	return subtle.ConstantTimeCompare(got, []byte(d.cfg.Token)) == 1
}

type sendBody struct {
	To   string `json:"to"`
	Text string `json:"text"`
	Key  string `json:"idempotency_key"`
}

func (d *Door) send(w http.ResponseWriter, r *http.Request, id string, h Handler) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "body too large")
		return
	}
	body, err := decodeSend(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "body: {to, text, idempotency_key}")
		return
	}
	digits, ok := phoneDigits(body.To)
	if !ok {
		writeError(w, http.StatusBadRequest, "to: international number, + then 8 to 15 digits (no group)")
		return
	}
	// The text leaves exactly as confirmed; only an empty one is refused.
	text := body.Text
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > MaxTextRunes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("text: 1 to %d characters", MaxTextRunes))
		return
	}
	key := strings.TrimSpace(body.Key)
	if len(key) < 8 || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "idempotency_key: 8 to 128 characters")
		return
	}

	key = id + ":" + key

	// A key already used answers first, whatever the connection does now.
	d.mu.Lock()
	now := d.cfg.Now()
	d.prune(now)
	if prev, ok := d.done[key]; ok {
		d.mu.Unlock()
		if prev.uncertain {
			writeError(w, http.StatusConflict, "this send ended with an unknown outcome: it is never sent again")
			return
		}
		writeJSON(w, http.StatusOK, prev.sent)
		return
	}
	if d.pending[key] {
		d.mu.Unlock()
		writeError(w, http.StatusConflict, "this send is already in progress")
		return
	}
	d.mu.Unlock()

	// Not paired or not connected: a clean refusal, nothing left.
	if st, err := h.DoorStatus(r.Context()); err != nil || !st.LoggedIn || !st.Connected {
		writeError(w, http.StatusServiceUnavailable, "WhatsApp is not connected: nothing was sent")
		return
	}

	d.mu.Lock()
	now = d.cfg.Now()
	d.prune(now)
	if _, ok := d.done[key]; ok || d.pending[key] {
		d.mu.Unlock()
		writeError(w, http.StatusConflict, "this send is already in progress")
		return
	}
	win := d.windows[id]
	if win == nil {
		win = &sendWindow{}
		d.windows[id] = win
	}
	if len(win.minute) >= d.cfg.Limits.PerMinute || len(win.day) >= d.cfg.Limits.PerDay {
		d.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, "send limit reached: nothing was sent")
		return
	}
	d.pending[key] = true
	win.minute = append(win.minute, now)
	win.day = append(win.day, now)
	d.mu.Unlock()

	sent, err := h.DoorSend(r.Context(), digits, text)

	d.mu.Lock()
	delete(d.pending, key)
	// A failed send is remembered too: WhatsApp may have taken it, so the
	// same key is never sent again.
	d.done[key] = doneSend{sent: sent, at: d.cfg.Now(), uncertain: err != nil}
	d.mu.Unlock()
	if err != nil {
		// Never the error text: it can name the recipient.
		d.cfg.Log.Warn("http door send failed: outcome unknown")
		writeError(w, http.StatusBadGateway, "WhatsApp did not confirm the send")
		return
	}
	d.cfg.Log.Info("http door message sent", "id", sent.MessageID)
	writeJSON(w, http.StatusOK, sent)
}

// decodeSend reads exactly one JSON object with exactly the three fields,
// names matched case-sensitively, nothing after it.
func decodeSend(raw []byte) (sendBody, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return sendBody{}, err
	}
	for name := range fields {
		if name != "to" && name != "text" && name != "idempotency_key" {
			return sendBody{}, fmt.Errorf("unknown field")
		}
	}
	var body sendBody
	for name, dst := range map[string]*string{"to": &body.To, "text": &body.Text, "idempotency_key": &body.Key} {
		value, ok := fields[name]
		if !ok {
			return sendBody{}, fmt.Errorf("missing field")
		}
		if err := json.Unmarshal(value, dst); err != nil {
			return sendBody{}, err
		}
	}
	return body, nil
}

// prune drops counters and idempotency results older than their window.
func (d *Door) prune(now time.Time) {
	keep := func(ts []time.Time, window time.Duration) []time.Time {
		i := 0
		for i < len(ts) && now.Sub(ts[i]) >= window {
			i++
		}
		return ts[i:]
	}
	for id, win := range d.windows {
		win.minute = keep(win.minute, time.Minute)
		win.day = keep(win.day, 24*time.Hour)
		if len(win.day) == 0 {
			delete(d.windows, id)
		}
	}
	for k, v := range d.done {
		if now.Sub(v.at) >= 24*time.Hour {
			delete(d.done, k)
		}
	}
}

// phoneDigits accepts « +33612345678 » (spaces, dots, dashes and brackets
// ignored) and returns the digits; a group or any JID is refused.
func phoneDigits(raw string) (string, bool) {
	s := strings.NewReplacer(" ", "", ".", "", "-", "", "(", "", ")", "").Replace(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "+") {
		return "", false
	}
	digits := s[1:]
	if len(digits) < 8 || len(digits) > 15 || digits[0] == '0' {
		return "", false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return digits, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
