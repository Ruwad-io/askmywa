package httpdoor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const token = "0123456789abcdef0123456789abcdef-test"

type fake struct {
	down  bool
	mu    sync.Mutex
	sends []string
	fail  error
	names map[string]string
}

func (f *fake) DoorStatus(context.Context) (Status, error) {
	return Status{Connected: !f.down, LoggedIn: true, SendOnly: true}, nil
}

func (f *fake) DoorContactName(_ context.Context, digits string) (string, error) {
	return f.names[digits], nil
}

func (f *fake) DoorSend(_ context.Context, digits, text string) (Sent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return Sent{}, f.fail
	}
	f.sends = append(f.sends, digits+":"+text)
	return Sent{MessageID: "3EB0TEST", Timestamp: time.Unix(0, 0).UTC()}, nil
}

func newDoor(t *testing.T, f *fake, limits Limits, now func() time.Time) *Door {
	t.Helper()
	cfg := Config{Addr: "127.0.0.1:0", Token: token, Limits: limits, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: now}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return New(cfg, f)
}

func call(d *Door, method, path, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, req)
	return rec
}

func TestValidateRefusesAWeakOrOpenDoor(t *testing.T) {
	ok := Limits{PerMinute: 1, PerDay: 1}
	for _, cfg := range []Config{
		{Addr: "", Token: token, Limits: ok},
		{Addr: ":8080", Token: "short", Limits: ok},
		{Addr: ":8080", Token: token, Limits: Limits{}},
	} {
		if cfg.Validate() == nil {
			t.Fatalf("accepted %+v", cfg)
		}
	}
}

func TestEveryRouteNeedsTheSecret(t *testing.T) {
	f := &fake{}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	for _, auth := range []string{"", "Bearer wrong", "Basic " + token, "Bearer " + token + "x"} {
		for _, r := range [][2]string{{http.MethodGet, "/v1/status"}, {http.MethodGet, "/v1/contact?phone=%2B33600000001"}, {http.MethodPost, "/v1/send"}} {
			if rec := call(d, r[0], r[1], auth, `{}`); rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with %q: %d", r[0], r[1], auth, rec.Code)
			}
		}
	}
	if len(f.sends) != 0 {
		t.Fatal("sent without the secret")
	}
}

func TestOnlyThreeRoutes(t *testing.T) {
	d := newDoor(t, &fake{}, Limits{PerMinute: 5, PerDay: 5}, nil)
	for _, r := range [][2]string{{http.MethodGet, "/v1/chats"}, {http.MethodGet, "/v1/messages"}, {http.MethodPost, "/v1/status"}, {http.MethodGet, "/v1/send"}} {
		if rec := call(d, r[0], r[1], "Bearer "+token, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: %d", r[0], r[1], rec.Code)
		}
	}
}

func TestContactName(t *testing.T) {
	d := newDoor(t, &fake{names: map[string]string{"33600000001": "Karim"}}, Limits{PerMinute: 5, PerDay: 5}, nil)
	if rec := call(d, http.MethodGet, "/v1/contact?phone=%2B33600000001", "Bearer "+token, ""); !strings.Contains(rec.Body.String(), `"name":"Karim"`) {
		t.Fatalf("known: %s", rec.Body)
	}
	if rec := call(d, http.MethodGet, "/v1/contact?phone=%2B33600000002", "Bearer "+token, ""); !strings.Contains(rec.Body.String(), `"name":null`) {
		t.Fatalf("unknown: %s", rec.Body)
	}
	if rec := call(d, http.MethodGet, "/v1/contact?phone=0600000001", "Bearer "+token, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("national number: %d", rec.Code)
	}
}

func TestSendRefusesGroupsBadNumbersAndBadBodies(t *testing.T) {
	f := &fake{}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	for _, body := range []string{
		`{"to":"120363000000000000@g.us","text":"x","idempotency_key":"key-00001"}`,
		`{"to":"33600000001","text":"x","idempotency_key":"key-00001"}`,
		`{"to":"+33600000001","text":"   ","idempotency_key":"key-00001"}`,
		`{"to":"+33600000001","text":"x","idempotency_key":"short"}`,
		`{"to":"+33600000001","text":"x","idempotency_key":"key-00001","path":"/etc/passwd"}`,
		`{"to":"+33600000001","text":"` + strings.Repeat("a", MaxTextRunes+1) + `","idempotency_key":"key-00001"}`,
	} {
		if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%.60s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(f.sends) != 0 {
		t.Fatal("a refused body was sent")
	}
}

func TestSameKeySendsOnce(t *testing.T) {
	f := &fake{}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	body := `{"to":"+33 6 00 00 00 01","text":"Bonjour","idempotency_key":"draft-1:v1"}`
	for i := 0; i < 3; i++ {
		if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "3EB0TEST") {
			t.Fatalf("try %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if len(f.sends) != 1 || f.sends[0] != "33600000001:Bonjour" {
		t.Fatalf("sends: %v", f.sends)
	}
}

func TestLimitsPerMinuteAndPerDay(t *testing.T) {
	f := &fake{}
	now := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	d := newDoor(t, f, Limits{PerMinute: 2, PerDay: 3}, func() time.Time { return now })
	send := func(key string) int {
		return call(d, http.MethodPost, "/v1/send", "Bearer "+token, `{"to":"+33600000001","text":"x","idempotency_key":"`+key+`"}`).Code
	}
	if send("key-00001") != 200 || send("key-00002") != 200 {
		t.Fatal("first two refused")
	}
	if code := send("key-00003"); code != http.StatusTooManyRequests {
		t.Fatalf("third in the minute: %d", code)
	}
	now = now.Add(time.Minute)
	if send("key-00004") != 200 {
		t.Fatal("next minute refused")
	}
	if code := send("key-00005"); code != http.StatusTooManyRequests {
		t.Fatalf("fourth in the day: %d", code)
	}
	if len(f.sends) != 3 {
		t.Fatalf("sends: %d", len(f.sends))
	}
}

func TestAFailedSendIsNotRemembered(t *testing.T) {
	f := &fake{fail: errors.New("boom")}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	body := `{"to":"+33600000001","text":"x","idempotency_key":"key-00001"}`
	if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusBadGateway {
		t.Fatalf("failure: %d", rec.Code)
	}
	if strings.Contains(call(d, http.MethodGet, "/v1/status", "Bearer "+token, "").Body.String(), "boom") {
		t.Fatal("error leaked")
	}
}

func TestNotConnectedIsACleanRefusal(t *testing.T) {
	f := &fake{down: true}
	d := newDoor(t, f, Limits{PerMinute: 1, PerDay: 1}, nil)
	rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, `{"to":"+33600000001","text":"x","idempotency_key":"key-00001"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "nothing was sent") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.down = false
	if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, `{"to":"+33600000001","text":"x","idempotency_key":"key-00002"}`); rec.Code != http.StatusOK {
		t.Fatalf("a refusal must not use the limit: %d", rec.Code)
	}
}

func TestAFailedSendIsNeverResent(t *testing.T) {
	f := &fake{fail: errors.New("send to 33600000001@s.whatsapp.net: timeout")}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	body := `{"to":"+33600000001","text":"x","idempotency_key":"key-00001"}`
	if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusBadGateway {
		t.Fatalf("first: %d", rec.Code)
	}
	f.fail = nil
	if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusConflict {
		t.Fatalf("a key whose outcome is unknown was tried again: %d", rec.Code)
	}
	if len(f.sends) != 0 {
		t.Fatalf("resent: %v", f.sends)
	}
}

func TestAnAnsweredKeyAnswersEvenWhenDisconnected(t *testing.T) {
	f := &fake{}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	body := `{"to":"+33600000001","text":"x","idempotency_key":"key-00001"}`
	call(d, http.MethodPost, "/v1/send", "Bearer "+token, body)
	f.down = true
	if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusOK {
		t.Fatalf("replay while disconnected: %d (a 503 would read as « nothing was sent »)", rec.Code)
	}
}

func TestStrictBody(t *testing.T) {
	f := &fake{}
	d := newDoor(t, f, Limits{PerMinute: 5, PerDay: 5}, nil)
	for _, body := range []string{
		`{"TO":"+33600000001","text":"x","idempotency_key":"key-00001"}`,
		`{"to":"+33600000001","text":"x","idempotency_key":"key-00001"} {"to":"+33600000002"}`,
		`{"to":"+33600000001","text":"x"}`,
	} {
		if rec := call(d, http.MethodPost, "/v1/send", "Bearer "+token, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", body, rec.Code)
		}
	}
	call(d, http.MethodPost, "/v1/send", "Bearer "+token, `{"to":"+33600000001","text":"  Bonjour\n","idempotency_key":"key-00009"}`)
	if len(f.sends) != 1 || f.sends[0] != "33600000001:  Bonjour\n" {
		t.Fatalf("the text must leave exactly as confirmed: %q", f.sends)
	}
}

type fakeAccounts struct {
	handlers map[string]Handler
	deleted  []string
}

func (a *fakeAccounts) Lookup(id string) (Handler, bool) { h, ok := a.handlers[id]; return h, ok }
func (a *fakeAccounts) Pair(id string, start bool) (PairState, error) {
	return PairState{State: "starting"}, nil
}
func (a *fakeAccounts) Delete(id string) (bool, error) {
	if id == "primary" {
		return false, ErrOriginalAccount
	}
	a.deleted = append(a.deleted, id)
	delete(a.handlers, id)
	return true, nil
}

func TestRepliesToSamePersonUseDistinctAccounts(t *testing.T) {
	primary, second := &fake{}, &fake{}
	const id = "11111111-1111-4111-8111-111111111111"
	door := newDoor(t, primary, Limits{PerDay: 10, PerMinute: 10}, nil)
	door.cfg.Accounts = &fakeAccounts{handlers: map[string]Handler{"primary": primary, id: second}}
	for _, account := range []string{"primary", id} {
		for range 2 {
			got := call(door, "POST", "/v1/accounts/"+account+"/send", "Bearer "+token, `{"to":"+33600000098","text":"`+account+`","idempotency_key":"same-key-123"}`)
			if got.Code != 200 {
				t.Fatal(got.Code)
			}
		}
	}
	if len(primary.sends) != 1 || primary.sends[0] != "33600000098:primary" || len(second.sends) != 1 || second.sends[0] != "33600000098:"+id {
		t.Fatal("incorrect session or replay")
	}
	unknown := call(door, "POST", "/v1/accounts/22222222-1111-4111-8111-111111111111/send", "Bearer "+token, "{}")
	if unknown.Code != 404 {
		t.Fatal("unknown account fell back")
	}
	if got := call(door, "POST", "/v1/accounts/"+id+"/pair", "", "{}"); got.Code != 401 {
		t.Fatal("unprotected pairing")
	}
}

func TestSendLimitsArePerNumber(t *testing.T) {
	primary, second := &fake{}, &fake{}
	const id = "11111111-1111-4111-8111-111111111111"
	door := newDoor(t, primary, Limits{PerDay: 10, PerMinute: 1}, nil)
	door.cfg.Accounts = &fakeAccounts{handlers: map[string]Handler{"primary": primary, id: second}}
	send := func(path, key string) int {
		return call(door, "POST", path, "Bearer "+token, `{"to":"+33600000098","text":"x","idempotency_key":"`+key+`"}`).Code
	}
	if code := send("/v1/send", "key-00001"); code != 200 {
		t.Fatalf("first send: %d", code)
	}
	// The historical route and the original account's named route share one limit.
	if code := send("/v1/accounts/primary/send", "key-00002"); code != http.StatusTooManyRequests {
		t.Fatalf("second send of the original number: %d", code)
	}
	if code := send("/v1/accounts/"+id+"/send", "key-00003"); code != 200 {
		t.Fatalf("another number was blocked: %d", code)
	}
	if len(primary.sends) != 1 || len(second.sends) != 1 {
		t.Fatalf("sends: %v %v", primary.sends, second.sends)
	}
}

func TestDeleteAccountRoute(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	accounts := &fakeAccounts{handlers: map[string]Handler{"primary": &fake{}, id: &fake{}}}
	door := newDoor(t, &fake{}, Limits{PerDay: 10, PerMinute: 10}, nil)
	door.cfg.Accounts = accounts
	if got := call(door, "DELETE", "/v1/accounts/"+id, "", ""); got.Code != 401 || len(accounts.deleted) != 0 {
		t.Fatal("unprotected deletion")
	}
	got := call(door, "DELETE", "/v1/accounts/"+id, "Bearer "+token, "")
	if got.Code != 200 || strings.TrimSpace(got.Body.String()) != `{"deleted":true,"unlinked":true}` || len(accounts.deleted) != 1 {
		t.Fatalf("delete: %d %s", got.Code, got.Body.String())
	}
	if got := call(door, "DELETE", "/v1/accounts/primary", "Bearer "+token, ""); got.Code != 400 {
		t.Fatalf("original account: %d", got.Code)
	}
	if got := call(door, "GET", "/v1/accounts/"+id, "Bearer "+token, ""); got.Code != 404 {
		t.Fatalf("GET on an account: %d", got.Code)
	}
	if got := call(door, "DELETE", "/v1/accounts/not-a-uuid", "Bearer "+token, ""); got.Code != 404 {
		t.Fatalf("invalid id: %d", got.Code)
	}
}
